// Every way out of a secret with unsaved settings asks first.

import * as React from "react"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { _resetWorkspaceStoreForTests } from "@/hooks/use-workspace"
import { clearStaleCache } from "@/lib/stale-cache"
import { useAppStore } from "@/lib/store"
import CredentialsPage from "../page"

// ── A router whose search params the page actually reads back ───────────────
const nav = vi.hoisted(() => {
  let search = ""
  const listeners = new Set<() => void>()
  // Next answers a navigation after the key press; `late` holds the answers back.
  let late: (() => void)[] | null = null
  const set = (url: string) => {
    if (late) { late.push(() => apply(url)); return }
    apply(url)
  }
  const apply = (url: string) => {
    const i = url.indexOf("?")
    search = i === -1 ? "" : url.slice(i + 1)
    listeners.forEach((l) => l())
  }
  return {
    get search() { return search },
    reset(q = "") { search = q; late = null },
    hold() { return (late = []) },
    subscribe(l: () => void) { listeners.add(l); return () => listeners.delete(l) },
    push: vi.fn((url: string) => set(url)),
    replace: vi.fn((url: string) => set(url)),
  }
})

vi.mock("next/navigation", async () => {
  const React = await import("react")
  return {
    useRouter: () => ({ push: nav.push, replace: nav.replace, prefetch: vi.fn(), back: vi.fn(), forward: vi.fn(), refresh: vi.fn() }),
    useSearchParams: () => {
      const s = React.useSyncExternalStore(nav.subscribe, () => nav.search, () => nav.search)
      return React.useMemo(() => new URLSearchParams(s), [s])
    },
    usePathname: () => "/credentials",
  }
})

const h = vi.hoisted(() => ({
  role: "OWNER" as string,
  capabilities: [] as string[],
  apiFetch: vi.fn(),
  mobile: false,
}))

vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => h.mobile }))
vi.mock("@/hooks/use-paymaster", () => ({
  useSubscriptionUsage: () => ({ data: { rows: [] }, loading: false, error: null, notConfigured: false }),
  useCredentialSpendThisMonth: () => ({ data: { rows: [] }, loading: false, error: null, notConfigured: false }),
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))
vi.mock("next/link", () => ({
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  default: ({ href, children, ...rest }: any) => <a href={href} {...rest}>{children}</a>,
}))
vi.mock("@/hooks/use-abilities", async () => {
  const { defineAbilitiesFor } = await import("@/lib/permissions/abilities")
  const { hasCapability } = await import("@/lib/capabilities")
  return {
    useAbilities: () => ({
      abilities: defineAbilitiesFor(h.role as never),
      role: h.role,
      capabilities: h.capabilities,
      hasCapability: (cap: never) => hasCapability(h.capabilities, cap),
      loading: false,
    }),
  }
})

// Children with their own suites are stubbed; the page shell is what is under test.
vi.mock("@/components/features/credentials/add-secret-sheet", () => ({
  AddSecretSheet: ({ open, initial }: { open: boolean; initial?: { itemType?: string } }) =>
    open ? <div data-testid="add-secret-sheet" data-kind={initial?.itemType ?? "secret"} /> : null,
}))
vi.mock("@/components/features/credentials/rotation-dialog", () => ({ RotationDialog: () => <div data-testid="rotation-dialog" /> }))

const DAY = 24 * 3600 * 1000
function makeCredential(overrides: Record<string, unknown> = {}) {
  return {
    id: "cred_1",
    name: "STRIPE_API_KEY",
    description: null,
    type: "API_KEY",
    provider: "CUSTOM_CLI",
    status: "ACTIVE",
    scope: "WORKSPACE",
    crew_id: null,
    crew_ids: [],
    account_label: null,
    account_email: null,
    username: null,
    token_expires_at: null,
    last_checked_at: null,
    last_error: null,
    last_used_at: new Date(Date.now() - DAY).toISOString(),
    last_used_ips: [],
    tags: [],
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    _count_agent_credentials: 0,
    agent_names: [],
    agent_ids: [],
    mcp_used: false,
    security_level: 1,
    sensitivity: "STANDARD",
    ...overrides,
  }
}

function ok(body: unknown): Response {
  return { ok: true, status: 200, json: async () => body } as unknown as Response
}
function fail(status: number): Response {
  return { ok: false, status, json: async () => ({}) } as unknown as Response
}

interface Routes {
  credentials?: unknown[]
  /** `?kind=provider_login` — defaults to the rows of `credentials` that carry a login. */
  logins?: unknown[]
  pools?: unknown[]
  poolDetails?: Record<string, unknown>
  bindings?: unknown[]
  preferences?: Record<string, unknown>
  crews?: unknown[]
  agents?: unknown[]
  single?: Response
  dependents?: Record<string, unknown[]>
  /** Answer the single-secret fetch only after a real timer, like a network round trip. */
  singleDelayMs?: number
}
function routeApi({ credentials = [], logins, pools = [], poolDetails = {}, bindings = [], preferences = {}, crews = [], agents = [], single, dependents = {}, singleDelayMs }: Routes = {}) {
  h.apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.startsWith("/api/v1/workspaces")) return ok([{ id: "ws1", name: "Test" }])
    if (url === "/api/v1/me/preferences") return ok(preferences)
    if (url.includes("/access/me")) return ok({ actions: Object.fromEntries(["view_metadata", "edit", "rotate", "delete", "lower_sensitivity"].map((a) => [a, { state: "allowed", reason: "role" }])) })
    if (url.startsWith("/api/v1/me/preferences/")) return ok({})
    if (init?.method === "DELETE" || init?.method === "PATCH") return ok({})
    if (url === "/api/v1/provider-logins/pools") return ok({ items: pools, next_cursor: null })
    const pool = /^\/api\/v1\/provider-logins\/pools\/([^/?]+)$/.exec(url)
    if (pool) return poolDetails[decodeURIComponent(pool[1])] ? ok(poolDetails[decodeURIComponent(pool[1])]) : fail(404)
    if (url.startsWith("/api/v1/credentials/bindings?")) return ok({ bindings })
    if (url.startsWith("/api/v1/credentials?") && url.includes("kind=provider_login") && logins) return ok(logins)
    if (url.startsWith("/api/v1/credentials?")) return ok(credentials)
    const dep = /\/api\/v1\/credentials\/([^/?]+)\/dependents/.exec(url)
    if (dep) return ok({ routines: dependents[decodeURIComponent(dep[1])] ?? [] })
    if (/^\/api\/v1\/credentials\/[^/?]+\?/.test(url)) {
      if (singleDelayMs) await new Promise((r) => setTimeout(r, singleDelayMs))
      return single ?? fail(404)
    }
    if (url.startsWith("/api/v1/crews?")) return ok(crews)
    if (url.startsWith("/api/v1/agents?")) return ok(agents)
    return ok([])
  })
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(<QueryClientProvider client={client}><CredentialsPage /></QueryClientProvider>)
}

function query() {
  return new URLSearchParams(nav.search)
}

beforeEach(() => {
  h.role = "OWNER"
  h.capabilities = []
  h.mobile = false
  h.apiFetch.mockReset()
  nav.reset()
  nav.push.mockClear()
  nav.replace.mockClear()
  clearStaleCache()
  act(() => useAppStore.getState().setSecondaryPanelOpen(false))
  _resetWorkspaceStoreForTests()
  try { localStorage.clear() } catch { /* jsdom */ }
})


const POOL = { id: "pool_1", name: "Main", provider: "ANTHROPIC", mode: "api_key", allow_cross_owner: false, revision: 1, members: [] }

const settings = async () => {
  await screen.findByLabelText("Description")
  fireEvent.change(screen.getByLabelText("Description"), { target: { value: "typed" } })
}
const panel = () => within(document.querySelector('[data-slot="secondary-panel"]') as HTMLElement)
const answer = (name: string) => fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name }))

const EXITS: [string, () => void, (q: URLSearchParams) => void][] = [
  ["\u2039 back", () => fireEvent.click(panel().getByRole("button", { name: "Back to Secrets" })), (q) => expect(q.get("id")).toBeNull()],
  ["another secret", () => fireEvent.click(panel().getByText("OTHER_KEY")), (q) => expect(q.get("id")).toBe("cred_2")],
  ["another section", () => fireEvent.click(panel().getByText("Value history")), (q) => expect(q.get("tab")).toBe("history")],
]

describe("leaving a secret with unsaved settings", () => {
  beforeEach(() => {
    nav.reset("id=cred_1&tab=settings")
    routeApi({ credentials: [makeCredential(), makeCredential({ id: "cred_2", name: "OTHER_KEY" })] })
  })

  it.each(EXITS)("%s asks; Stay keeps the text", async (_name, leave) => {
    renderPage()
    await settings()
    leave()
    expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
    answer("Stay")
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    expect(query().get("id")).toBe("cred_1")
    expect(query().get("tab")).toBe("settings")
    expect(screen.getByLabelText("Description")).toHaveValue("typed")
  })

  it.each(EXITS)("%s goes on after Discard, asked once", async (_name, leave, landed) => {
    renderPage()
    await settings()
    leave()
    answer("Discard")
    await waitFor(() => landed(query()))
    expect(screen.queryByRole("alertdialog")).toBeNull()
  })

  it.each(EXITS)("%s goes at once without edits", async (_name, leave, landed) => {
    renderPage()
    await screen.findByLabelText("Description")
    leave()
    expect(screen.queryByRole("alertdialog")).toBeNull()
    landed(query())
  })

  it("Save and leave stores the text, then goes", async () => {
    // The list answers with what the save stored, a moment later.
    const stored = makeCredential()
    routeApi({ credentials: [stored, makeCredential({ id: "cred_2", name: "OTHER_KEY" })] })
    const answered = h.apiFetch.getMockImplementation()!
    h.apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      if (init?.method === "PATCH") {
        await new Promise((r) => setTimeout(r, 0))
        Object.assign(stored, JSON.parse(String(init.body)))
      }
      return answered(url, init)
    })
    renderPage()
    await settings()
    fireEvent.click(panel().getByText("OTHER_KEY"))
    answer("Save and leave")
    await waitFor(() => expect(query().get("id")).toBe("cred_2"))
    expect(h.apiFetch.mock.calls.filter(([, init]) => init?.method === "PATCH")).toHaveLength(1)
  })

  it("deleting the secret closes it without asking about the edits", async () => {
    renderPage()
    await settings()
    fireEvent.click(await screen.findByRole("button", { name: "Delete…" }))
    const dialog = await screen.findByRole("alertdialog").catch(() => screen.getByRole("dialog"))
    const typed = within(dialog).queryByRole("textbox")
    if (typed) fireEvent.change(typed, { target: { value: "STRIPE_API_KEY" } })
    fireEvent.click(within(dialog).getByRole("button", { name: /^Delete/ }))
    await waitFor(() => expect(query().get("id")).toBeNull())
    expect(screen.queryByText(/^Leave with/)).toBeNull()
  })

  it("browser Back asks too", async () => {
    window.history.replaceState({}, "", "/credentials?id=cred_1&tab=settings")
    renderPage()
    await settings()
    window.history.replaceState({}, "", "/credentials?id=cred_1")
    act(() => { window.dispatchEvent(new PopStateEvent("popstate")) })
    expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
    answer("Stay")
    expect(screen.getByLabelText("Description")).toHaveValue("typed")
    window.history.replaceState({}, "", "/")
  })

  it("the section that is open already asks nothing", async () => {
    renderPage()
    await settings()
    fireEvent.click(panel().getByTestId("vault-level-settings"))
    expect(screen.queryByRole("alertdialog")).toBeNull()
    expect(screen.getByLabelText("Description")).toHaveValue("typed")
  })
})

describe("leaving an account group with an unsaved name", () => {
  it.each([["Accounts", "pool_1"], ["AI providers", null]])("%s asks; Stay keeps the name", async (label, pool) => {
    nav.reset("space=providers&pool=pool_1&tab=settings")
    routeApi({ pools: [POOL], poolDetails: { pool_1: POOL } })
    renderPage()
    const page = await waitFor(() => { const el = document.querySelector('[data-slot="account-group-page"]') as HTMLElement; expect(el).not.toBeNull(); return within(el) })
    const name = await page.findByLabelText("Name")
    fireEvent.change(name, { target: { value: "typed" } })
    fireEvent.click(page.queryByRole("tab", { name: label }) ?? page.getByRole("button", { name: label }))
    expect(screen.getByRole("alertdialog")).toHaveTextContent("unsaved change")
    answer("Stay")
    expect(page.getByLabelText("Name")).toHaveValue("typed")
    expect(query().get("pool")).toBe("pool_1")
    fireEvent.click(page.queryByRole("tab", { name: label }) ?? page.getByRole("button", { name: label }))
    answer("Discard")
    await waitFor(() => expect(query().get("pool")).toBe(pool))
  })
})
