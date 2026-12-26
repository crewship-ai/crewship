import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

// The real layout and the real agent page: a new slug changes the address while
// the page is open, and what is typed on it meanwhile has to survive that.

const h = vi.hoisted(() => ({ realtime: new Map<string, Set<(event: unknown) => void>>() }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn(), prefetch: vi.fn(), back: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/crews",
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }))
vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({ abilities: { can: () => true }, role: "MANAGER", capabilities: [], hasCapability: () => false, loading: false }),
}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "u1" } } }), useSession: () => ({ data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-realtime", async () => {
  const { useEffect } = await import("react")
  const useRealtimeEvent = (type: string, fn: (event: unknown) => void) => useEffect(() => {
    const all = h.realtime.get(type) ?? new Set()
    h.realtime.set(type, all.add(fn))
    return () => { all.delete(fn) }
  }, [type, fn])
  return { useRealtimeEvent, useRealtimeEventSafe: useRealtimeEvent }
})
vi.mock("@/hooks/use-crew-creation-access", () => ({ useCrewCreationAccess: () => ({ canCreateCrew: true, canCreateAgent: true, loading: false }) }))
vi.mock("@/hooks/use-provisioning-status", () => ({ useProvisioningStatus: () => ({ detail: [] }) }))
vi.mock("@/hooks/use-credential-readiness", () => ({ useCredentialReadiness: () => ({ gapsByCredential: new Map() }) }))
vi.mock("@/hooks/use-user-preference", () => ({ useUserPreference: (_k: string, d: unknown) => [d, vi.fn(), { ready: true }] }))
vi.mock("@/components/features/crews/bottom-panel", () => ({ BottomPanel: () => null }))
vi.mock("@/components/features/crews/crews-panel", async (original) => ({ ...(await original<object>()), CrewsPanel: () => null }))
vi.mock("@/components/features/crews/crew-spend", () => ({ useCrewSpend: () => null }))

import { CrewsLayout } from "@/components/features/crews/crews-layout"

const first = {
  id: "a1", workspace_id: "ws", crew_id: "c1", name: "Alice", slug: "alice", description: null, role_title: null,
  agent_role: "AGENT", lead_mode: null, status: "IDLE", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC",
  llm_model: "claude-sonnet-4-5", system_prompt: null, timeout_seconds: 1800, tool_profile: "CODING", memory_enabled: true,
  avatar_seed: null, avatar_style: null, avatar_url: "/a.svg", updated_at: "v1", crew: { id: "c1", name: "Ops", slug: "ops", color: null }, pays_with: null,
}
const crews = [{ id: "c1", name: "Ops", slug: "ops", description: null, color: null, icon: null, created_at: "", _count: { agents: 1, members: 0 } }]

let stored: typeof first
let patches: Record<string, unknown>[]
let answer: Promise<void> | null
let reads: number

beforeEach(() => {
  h.realtime.clear()
  stored = first
  patches = []
  answer = null
  reads = 0
  window.history.replaceState(null, "", "/crews?agent=alice&tab=settings")
  window.matchMedia = ((media: string) => ({ matches: false, media, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia
  vi.spyOn(global, "fetch").mockImplementation(async (input, init) => {
    const url = new URL(String(input), "http://localhost")
    if (url.pathname === "/api/v1/agents/a1" && init?.method === "PATCH") {
      const body = JSON.parse(String(init.body))
      patches.push(body)
      stored = { ...stored, ...body, updated_at: `v${patches.length + 1}` }
      const saved = stored
      await answer
      return Response.json(saved)
    }
    if (url.pathname === "/api/v1/agents/a1") { reads++; return Response.json(stored) }
    // As the server does: only names and slugs that contain the search.
    if (url.pathname === "/api/v1/agents") return Response.json(stored.slug.includes(url.searchParams.get("q") ?? "") ? [stored] : [])
    return Response.json([])
  })
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

const name = () => screen.getByPlaceholderText("Filip")
const type = (field: HTMLElement, value: string) => fireEvent.change(field, { target: { value } })
const settle = () => act(async () => { await new Promise((r) => setTimeout(r, 20)) })
const statusChange = async () => {
  await act(async () => { for (const fn of [...(h.realtime.get("agent.status") ?? [])]) fn({ payload: { agent_id: "a1" } }) })
  await settle()
}

it("a new slug moves the address at once and keeps what is typed, also when the agent is read again", async () => {
  render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
  await waitFor(() => expect(name()).toHaveValue("Alice"))
  let land!: () => void
  answer = new Promise<void>((resolve) => { land = resolve })
  type(screen.getByLabelText(/^Slug/), "renamed")
  fireEvent.click(await screen.findByRole("button", { name: "Save" }))
  await waitFor(() => expect(patches).toEqual([{ slug: "renamed" }]))
  type(name(), "Later")

  // The server has the new slug, the page has not heard yet.
  await statusChange()
  expect(name()).toHaveValue("Later")

  await act(async () => land())
  answer = null
  await waitFor(() => expect(new URLSearchParams(window.location.search).get("agent")).toBe("renamed"))
  await settle()
  expect(name()).toHaveValue("Later")

  const before = reads
  await statusChange()
  expect(reads).toBeGreaterThan(before)
  expect(name()).toHaveValue("Later")

  fireEvent.click(await screen.findByRole("button", { name: "Save" }))
  await waitFor(() => expect(patches).toEqual([{ slug: "renamed" }, { name: "Later" }]))
  await settle()
  expect(name()).toHaveValue("Later")
  expect(screen.getByLabelText(/^Slug/)).toHaveValue("renamed")
})

it("keeps the agent and its edits when another one takes its old slug during the save", async () => {
  render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
  await waitFor(() => expect(name()).toHaveValue("Alice"))
  let land!: () => void
  answer = new Promise<void>((resolve) => { land = resolve })
  type(screen.getByLabelText(/^Slug/), "renamed")
  fireEvent.click(await screen.findByRole("button", { name: "Save" }))
  await waitFor(() => expect(patches).toEqual([{ slug: "renamed" }]))
  type(name(), "Later")

  const bob = { ...first, id: "a2", name: "Bob" }
  const serve = vi.mocked(global.fetch).getMockImplementation()!
  vi.mocked(global.fetch).mockImplementation(async (input, init) => {
    const { pathname } = new URL(String(input), "http://localhost")
    if (pathname === "/api/v1/agents") return Response.json([bob, stored])
    if (pathname === "/api/v1/agents/a2") return Response.json(bob)
    return serve(input, init)
  })
  await statusChange()
  expect(name()).toHaveValue("Later")
  await act(async () => land())
  answer = null
  await settle()
  expect(name()).toHaveValue("Later")
  expect(new URLSearchParams(window.location.search).get("agent")).toBe("renamed")
})

it.each([
  ["", []],
  [", even when another one has its slug", [{ ...first, id: "a2", name: "Bob" }]],
])("says the agent is not there once it is deleted%s", async (_, listed) => {
  render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
  await waitFor(() => expect(name()).toHaveValue("Alice"))
  vi.mocked(global.fetch).mockImplementation(async (input) =>
    new URL(String(input), "http://localhost").pathname === "/api/v1/agents/a1" ? Response.json({}, { status: 404 })
      : Response.json(new URL(String(input), "http://localhost").pathname === "/api/v1/agents/a2" ? listed[0] : listed))
  await statusChange()
  expect(await screen.findByText(/No agent is called/)).toBeInTheDocument()
})
