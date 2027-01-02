import { afterEach, expect, it, vi } from "vitest"
import { cleanup, render, screen, waitFor } from "@testing-library/react"

// Which actions the crew page hands to its tabs, for each role. The server
// checks the same: internal/api/router_crews.go and crews_update.go.
const h = vi.hoisted(() => ({ role: "MEMBER", manages: false, agentHere: false, overview: {} as Record<string, unknown>, team: {} as Record<string, unknown> }))
const upper = (role: string) => ["OWNER", "ADMIN", "MANAGER"].includes(role)

vi.mock("next/navigation", () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn(), prefetch: vi.fn(), back: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(""),
  usePathname: () => "/crews",
}))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: h.role, abilities: { can: () => upper(h.role) }, hasCapability: () => false, capabilities: [], loading: false }) }))
vi.mock("@/hooks/use-crew-management", () => ({ useCrewManagement: () => ({ trusted: true, canManage: h.manages, loading: false, error: false, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-crew-creation-access", () => ({ useCrewCreationAccess: () => ({ canCreateCrew: upper(h.role), canCreateAgent: upper(h.role) || h.agentHere, loading: false }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtime: () => ({ connected: true, status: "connected", subscribe: () => () => {}, on: () => () => {}, send: () => {} }), useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/components/features/crews/crew-spend", () => ({ useCrewSpend: () => null }))
vi.mock("@/components/features/crews/crew-overview", () => ({ CrewOverview: (props: Record<string, unknown>) => { h.overview = props; return <p>overview tab</p> } }))
vi.mock("@/components/features/crews/crew-team", async (original) => ({ ...(await original<object>()), CrewTeam: (props: Record<string, unknown>) => { h.team = props; return <p>team tab</p> } }))

import { CrewCanvas } from "../crew-canvas"

const crew = { id: "c1", workspace_id: "ws", name: "Ops", slug: "ops", description: null, color: null, icon: null, avatar_style: null, network_mode: "restricted", allowed_domains: [], container_memory_mb: 4096, container_cpus: 2, devcontainer_config: null, mise_config: null, created_at: "", updated_at: "" }

// GET /crews/{id}/containers as the server answers it (crewContainersResponse in crew_container_inventory.go).
const containers = [
  { name: "crewship-team-ops-c1", image: "docker.io/library/crewship-cache:8b43", kind: "crew", status: "running", cpu_percent: 0, memory_mb: 0, agent_count: 5 },
  { name: "crewship-svc-ops-db", image: "postgres:17", kind: "sidecar", status: "stopped", cpu_percent: null, memory_mb: null, agent_count: null },
]

async function offered(tab: "overview" | "team") {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const path = new URL(String(input), "http://localhost").pathname
    return Response.json(path === "/api/v1/crews" ? [crew] : path === "/api/v1/crews/c1" ? crew : path === "/api/v1/crews/c1/containers" ? { containers } : [])
  })
  render(<CrewCanvas workspaceId="ws" crewSlug="ops" agentsForCrew={[]} tab={tab} onTabChange={vi.fn()} saveGuardRef={{ current: null }} onCrewChanged={vi.fn()}
    onSelectAgent={vi.fn()} onOpenTerminal={vi.fn()} onOpenFiles={vi.fn()} onBackToCrews={vi.fn()} provisioning={{ detail: [] } as never} />)
  await screen.findByText(`${tab} tab`)
  const props = tab === "team" ? h.team : h.overview
  return ["onBuild", "onInstall", "onNewAgent", "onHire", "onApprove", "onRehire", "onExtend", "onRelease"].filter((name) => typeof props[name] === "function")
}

afterEach(() => { cleanup(); vi.restoreAllMocks() })

it.each([
  ["ADMIN", false, false, ["onBuild", "onInstall", "onNewAgent", "onHire"]],
  ["MANAGER", false, false, ["onBuild", "onNewAgent", "onHire"]],
  ["MANAGER", true, false, ["onBuild", "onInstall", "onNewAgent", "onHire"]],
  // A Manage grant lets a Member change the crew, but not build its image, which Install does next.
  ["MEMBER", true, false, []],
  ["MEMBER", false, true, ["onNewAgent"]],
  ["VIEWER", false, false, []],
] as const)("Overview for %s (manages the crew: %s, may add agents to it: %s)", async (role, manages, agentHere, actions) => {
  Object.assign(h, { role, manages, agentHere })
  expect(await offered("overview")).toEqual(actions)
})

it.each([
  ["MANAGER", false, ["onNewAgent", "onHire", "onApprove", "onRehire", "onExtend", "onRelease"]],
  ["MEMBER", true, ["onNewAgent"]],
  ["MEMBER", false, []],
] as const)("Team for %s (may add agents to the crew: %s)", async (role, agentHere, actions) => {
  Object.assign(h, { role, manages: false, agentHere })
  expect(await offered("team")).toEqual(actions)
})

it("hands on the running container, so that it can be stopped", async () => {
  Object.assign(h, { role: "ADMIN", manages: false, agentHere: false })
  await offered("overview")
  await waitFor(() => expect(h.overview.containers).toEqual(containers))
})
