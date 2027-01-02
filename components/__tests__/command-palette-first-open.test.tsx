import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

// The palette is on every page; the brand marks it draws beside credentials
// and integrations load only when a row needs one. These tests hold that load
// back, or fail it, and check that the palette and the top bar do not wait.

const brands = vi.hoisted(() => ({ requests: 0 }))
const lists = vi.hoisted(() => ({ credentials: true, integrations: true }))

vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", role: "OWNER" }) }))
vi.mock("@/hooks/use-auth", () => ({
  useIsInstanceAdmin: () => true,
  useSessionSafe: () => ({ data: { user: { id: "u-test" } }, status: "authenticated" }),
}))
vi.mock("@/hooks/use-access-mode", () => ({ useAccessMode: () => "trusted", useTrustedWorkspaceId: () => "ws-test", useRestrictedSurfaces: () => null }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("@/lib/api-fetch", () => ({
  broadcastSessionExpired: vi.fn(),
  apiFetch: vi.fn(async (input: RequestInfo | URL) => ({
    ok: true,
    json: async () => {
      const url = String(input)
      if (lists.credentials && url.includes("/credentials")) return [{ id: "c1", name: "Deploy token", provider: "GITHUB", type: "API_KEY" }]
      if (lists.integrations && /\/integrations\?/.test(url)) return [{ id: "i1", name: "linear", display_name: "Linear", transport: "http", icon: null, enabled: true }]
      return []
    },
  })),
}))
vi.mock("@/components/features/inbox/inbox-bell", () => ({ InboxBell: () => null }))
vi.mock("@/components/features/activity/activity-bell", () => ({ ActivityBell: () => null }))
vi.mock("@/components/layout/crewship-brand", () => ({ CrewshipMenu: () => null }))

/** The toolbar with the brand file loading as `load` says. Fresh modules: a loaded file stays loaded. */
async function renderToolbar(load: () => Promise<void>) {
  vi.resetModules()
  vi.doMock("@/components/command-palette-brands", async (importOriginal) => {
    brands.requests++
    await load()
    return importOriginal()
  })
  const { AppToolbar } = await import("@/components/layout/app-toolbar")
  const { useAppStore } = await import("@/lib/store")
  render(<><button type="button">Page button</button><AppToolbar /></>)
  return useAppStore
}

const pressPaletteKey = () => fireEvent.keyDown(document, { key: "k", ctrlKey: true })
const rowOf = (name: string) => screen.getByText(name).closest("[cmdk-item]") as HTMLElement

beforeEach(() => {
  brands.requests = 0
  lists.credentials = lists.integrations = true
})
afterEach(() => {
  cleanup()
  vi.doUnmock("@/components/command-palette-brands")
})

describe("the palette's first open", () => {
  it("takes typing at once and lists its rows while the brand marks are still loading", async () => {
    let arrive = () => {}
    await renderToolbar(() => new Promise((resolve) => { arrive = resolve }))
    await act(async () => {})
    expect(brands.requests).toBe(0)

    pressPaletteKey()
    // In the same tick as the key: nothing typed can land on the page behind.
    const field = screen.getByRole("combobox")
    expect(field).toHaveFocus()
    expect(screen.getByText("Routines")).toBeInTheDocument()
    fireEvent.change(field, { target: { value: "deploy" } })

    await screen.findByText("Deploy token")
    await waitFor(() => expect(brands.requests).toBe(1))
    expect(rowOf("Deploy token").querySelector("[data-credential-brand]")).toBeNull()

    await act(async () => { arrive() })
    await waitFor(() => expect(rowOf("Deploy token").querySelector("[data-credential-brand=GITHUB]")).not.toBeNull())
    expect(screen.getByRole("combobox")).toBe(field)
    expect(field).toHaveFocus()
    expect(field).toHaveValue("deploy")
  })

  // One kind at a time: Vitest answers a second import after a failed mock with the real file.
  it.each([
    ["credential", "Deploy token", "svg.lucide-key"],
    ["integration", "Linear", "svg.lucide-plug"],
  ])("keeps the %s row and the top bar when the brand marks cannot load", async (kind, name, glyph) => {
    lists.credentials = kind === "credential"
    lists.integrations = kind === "integration"
    await renderToolbar(() => Promise.reject(new Error("ChunkLoadError")))
    pressPaletteKey()
    await screen.findByText(name)
    await waitFor(() => expect(rowOf(name).querySelector(glyph)).not.toBeNull())
    expect(screen.getByRole("banner", { hidden: true })).toBeInTheDocument()
  })

  it.each([
    ["Escape", () => fireEvent.keyDown(screen.getByRole("combobox"), { key: "Escape" })],
    ["the key again", pressPaletteKey],
  ])("gives focus back to where the person was on %s", async (_how, close) => {
    await renderToolbar(() => Promise.resolve())
    const before = screen.getByRole("button", { name: "Page button" })
    before.focus()
    pressPaletteKey()
    expect(screen.getByRole("combobox")).toHaveFocus()
    close()
    await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull())
    expect(before).toHaveFocus()
  })
})
