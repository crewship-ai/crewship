import { afterEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, render, screen } from "@testing-library/react"

const who = vi.hoisted(() => ({ role: "MANAGER" as string | null, recipes: [] as { slug: string }[] }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: who.role }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn(async () => ({ ok: true, json: async () => who.recipes })) }))
vi.mock("@/components/features/recipes/recipe-install-sheet", () => ({ RecipeInstallSheet: () => null }))

import { DashboardEmpty } from "../dashboard-empty"

afterEach(() => { cleanup(); who.recipes = [] })

describe("DashboardEmpty", () => {
  it.each(["OWNER", "ADMIN", "MANAGER"])("offers New crew to %s", async (role) => {
    who.role = role
    render(<DashboardEmpty workspaceId="ws" />)
    expect(await screen.findByRole("link", { name: /New crew/ })).toHaveAttribute("href", "/crews?new=crew")
    expect(screen.getByText(/crewship crew create/)).toBeInTheDocument()
  })

  it.each(["MEMBER", "VIEWER", null])("tells %s who adds the first crew", async (role) => {
    who.role = role
    render(<DashboardEmpty workspaceId="ws" />)
    expect(await screen.findByText(/A workspace owner, admin or manager adds the first crew/)).toBeInTheDocument()
    expect(screen.queryByRole("link", { name: /New crew/ })).toBeNull()
    expect(screen.queryByText(/crewship crew create/)).toBeNull()
  })

  it.each([["OWNER", true], ["ADMIN", true], ["MANAGER", false], ["MEMBER", false]] as const)("offers the example, which only owners and admins may install, to %s: %s", async (role, offered) => {
    who.role = role
    who.recipes = [{ slug: "starter" }]
    render(<DashboardEmpty workspaceId="ws" />)
    await act(async () => {})
    expect(screen.queryByRole("button", { name: /See an example/ }) !== null).toBe(offered)
  })
})
