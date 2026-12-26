import { afterEach, describe, expect, it, vi } from "vitest"
import { cleanup, renderHook, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactNode } from "react"

const h = vi.hoisted(() => ({ fetch: vi.fn(), role: "MEMBER" as string | null, mode: "trusted", status: "authenticated" }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useAuth: () => ({ session: { user: { id: "me" } }, status: h.status }) }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: h.role, loading: false }) }))
vi.mock("@/hooks/use-access-mode", () => ({ useAccessMode: () => h.mode }))

import { useCrewCreationAccess } from "../use-crew-creation-access"

const members = (rows: unknown, ok = true) => h.fetch.mockResolvedValue({ ok, json: async () => rows })
function access(crewId: string | null = "c1") {
  const client = new QueryClient()
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
  return renderHook(() => useCrewCreationAccess("ws", crewId), { wrapper }).result
}

afterEach(() => { cleanup(); h.fetch.mockReset(); h.role = "MEMBER"; h.mode = "trusted"; h.status = "authenticated" })

describe("useCrewCreationAccess", () => {
  it.each(["OWNER", "ADMIN", "MANAGER"])("%s may create both, without asking the crew", (role) => {
    h.role = role
    expect(access().current).toEqual({ canCreateCrew: true, canCreateAgent: true, loading: false })
    expect(h.fetch).not.toHaveBeenCalled()
  })

  it.each(["MEMBER", "VIEWER"])("%s who manages this crew may add an agent to it, not create a crew", async (role) => {
    h.role = role
    members([{ user_id: "other", role: null }, { user_id: "me", role: "MANAGER" }])
    const result = access()
    expect(result.current).toEqual({ canCreateCrew: false, canCreateAgent: false, loading: true })
    await waitFor(() => expect(result.current).toEqual({ canCreateCrew: false, canCreateAgent: true, loading: false }))
    expect(h.fetch.mock.calls[0][0]).toBe("/api/v1/crews/c1/members?workspace_id=ws")
  })

  it.each([
    ["somebody else manages the crew", [{ user_id: "other", role: "MANAGER" }, { user_id: "me", role: null }], true],
    ["the person is not in the crew", [], true],
    ["the list does not load", [], false],
    ["the answer is not a list", {}, true],
  ])("a Member gets nothing when %s", async (_why, rows, ok) => {
    members(rows, ok)
    const result = access()
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current).toEqual({ canCreateCrew: false, canCreateAgent: false, loading: false })
  })

  it("a Member without an open crew gets nothing and nothing is asked", () => {
    expect(access(null).current).toEqual({ canCreateCrew: false, canCreateAgent: false, loading: false })
    expect(h.fetch).not.toHaveBeenCalled()
  })

  it("asks and offers nothing while the account is not known to be trusted", () => {
    h.mode = "restricted"
    h.role = "MANAGER"
    expect(access().current).toMatchObject({ canCreateCrew: false, canCreateAgent: false })
    h.mode = "loading"
    expect(access().current).toEqual({ canCreateCrew: false, canCreateAgent: false, loading: true })
    expect(h.fetch).not.toHaveBeenCalled()
  })
})
