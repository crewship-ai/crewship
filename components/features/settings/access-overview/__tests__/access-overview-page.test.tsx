import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"

const api = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => api(...a) }))
const h = vi.hoisted(() => ({ role: "ADMIN" as string | null }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws1", role: h.role, loading: false }) }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn(), back: vi.fn() }),
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/settings/access",
}))

import { AccessOverviewPage } from "../access-overview-page"

const person = (id: string, role: string, name: string) => ({ id: `m-${id}`, role, created_at: "2026-03-03T10:00:00Z", user: { id: `u-${id}`, email: `${id}@example.test`, full_name: name, avatar_url: null } })
const ROSTER = [person("ada", "ADMIN", "Ada Admin"), person("mel", "MEMBER", "Mel Member"), person("gus", "MEMBER", "Gus Guest")]
const TRUSTED = "Trusted access follows the workspace role and capabilities."
const GUEST = "Guest restrictions apply across this account."
const answer = (id: string, over = {}) => ({ membership_id: `m-${id}`, mode: "trusted", revision: 1, account_restricted: false, restriction_scope: "account", explanation: TRUSTED, decisions: [], ...over })
const guest = (decisions: unknown[]) => answer("gus", { mode: "restricted", account_restricted: true, explanation: GUEST, decisions })
const ok = (body: unknown) => ({ ok: true, status: 200, json: async () => body })
const refused = (status: number) => ({ ok: false, status, json: async () => ({}) })

let denied = ""
let changed = false
let effective: (memberId: string) => unknown

beforeEach(() => {
  denied = ""
  changed = false
  h.role = "ADMIN"
  effective = (id) => ok(answer(id.replace("m-", "")))
  api.mockReset()
  api.mockImplementation(async (url: string) => {
    if (denied && url.includes(denied)) return refused(403)
    const access = /\/members\/([^/]+)\/access\/effective/.exec(url)
    if (access) return effective(access[1])
    if (url.includes("/members/capabilities")) return ok({ members: ROSTER.map((m) => ({ user_id: m.user.id, role: m.role, capabilities: changed ? [] : ["chat", "routine.run"] })) })
    if (url.includes("/members?")) return ok(ROSTER.map(m => changed && m.id === "m-mel" ? { ...m, role: "VIEWER" } : m))
    return refused(404)
  })
})
afterEach(() => cleanup())

const newClient = () => new QueryClient({
  defaultOptions: { queries: { retry: false, staleTime: 30_000, refetchOnWindowFocus: false } },
})
function renderPage(url = "/settings/access", client = newClient()) {
  window.history.replaceState(null, "", url)
  render(<QueryClientProvider client={client}><AccessOverviewPage /></QueryClientProvider>)
}
const region = (name: string) => screen.findByRole("region", { name: `Access of ${name}` })

describe("Settings › Access overview", () => {
  it.each(["MANAGER", "MEMBER", "VIEWER", null])("shows nothing to %s and asks the server for nothing", (role) => {
    h.role = role
    renderPage("/settings/access?member=u-mel")
    expect(screen.getByText(/can’t open Access overview/)).toBeInTheDocument()
    expect(screen.queryByText("Mel Member")).toBeNull()
    expect(api).not.toHaveBeenCalled()
  })

  it("asks for a person first, then shows role, reach and abilities in the server's words", async () => {
    renderPage()
    expect(await screen.findByText("Choose a person")).toBeInTheDocument()
    expect(api.mock.calls.some(([u]) => String(u).includes("/access/effective"))).toBe(false)

    fireEvent.click(screen.getByRole("button", { name: /Mel Member/ }))
    const card = await region("Mel Member")
    expect(within(card).getByText("Member")).toBeInTheDocument()
    expect(within(card).getByText("Whole workspace")).toBeInTheDocument()
    expect(within(card).getByText(TRUSTED)).toBeInTheDocument()
    expect(within(card).getByText("No individual shares.")).toBeInTheDocument()
    expect(await within(card).findByText("Run routines")).toBeInTheDocument()
    // What the answer leaves out is said, not guessed.
    expect(within(card).getByText(/^Not covered here: crew membership.*suspended\.$/)).toBeInTheDocument()
    expect(window.location.search).toBe("?member=u-mel")
    // Read-only: nothing to press, and only reads were sent.
    expect(within(card).queryAllByRole("button")).toEqual([])
    expect(api.mock.calls.every(([, init]) => !init?.method || init.method === "GET")).toBe(true)
  })

  it.each(["focus", "reopen"])("refreshes role, abilities and access together on %s", async event => {
    const client = newClient()
    renderPage("/settings/access?member=u-mel", client)
    await within(await region("Mel Member")).findByText("Run routines")
    changed = true
    effective = () => ok(answer("mel", { explanation: "Changed access" }))
    if (event === "focus") act(() => { window.dispatchEvent(new Event("focus")) })
    else {
      cleanup()
      renderPage("/settings/access?member=u-mel", client)
    }
    await screen.findByText("Changed access")
    const card = within(await region("Mel Member"))
    expect(card.getByText("Viewer")).toBeInTheDocument()
    expect(card.queryByText("Run routines")).toBeNull()
    expect(card.getByText("None.")).toBeInTheDocument()
  })

  it("hides the old answer while a returning tab awaits confirmation", async () => {
    renderPage("/settings/access?member=u-mel")
    await region("Mel Member")
    const pending = vi.fn(() => new Promise(() => {}))
    effective = pending
    act(() => { document.dispatchEvent(new Event("visibilitychange", { bubbles: true })) })
    await waitFor(() => expect(pending).toHaveBeenCalled())
    await waitFor(() => expect(screen.queryByText(TRUSTED)).toBeNull())
    expect(screen.queryByText("Run routines")).toBeNull()
  })

  it("keeps the filtered selection on focus but waits for fresh rights", async () => {
    renderPage("/settings/access?member=u-mel")
    await region("Mel Member")
    const search = screen.getByRole("textbox", { name: "Search people" })
    fireEvent.change(search, { target: { value: "Mel" } })
    const row = screen.getByRole("button", { name: /Mel Member/ })
    let finish!: (value: unknown) => void
    const response = new Promise(resolve => { finish = resolve })
    changed = true
    effective = () => response
    act(() => { window.dispatchEvent(new Event("focus")) })
    await waitFor(() => expect(screen.queryByText(TRUSTED)).toBeNull())
    expect(row).toBeInTheDocument()
    expect(row).toHaveAttribute("aria-current", "true")
    expect(within(row).queryByText("Member")).toBeNull()
    expect(search).toHaveValue("Mel")
    expect(screen.queryByRole("button", { name: /Ada Admin/ })).toBeNull()
    expect(screen.queryByText("Run routines")).toBeNull()
    expect(document.querySelector("[data-state=loading]:not([data-quiet])")).toBeNull()
    finish(ok(answer("mel", { explanation: "Changed access" })))
    await screen.findByText("Changed access")
    expect(within(row).getByText("Viewer")).toBeInTheDocument()
    expect(search).toHaveValue("Mel")
    expect(within(await region("Mel Member")).getByText("None.")).toBeInTheDocument()
  })

  it.each(["/members?", "/members/capabilities", "/access/effective"])("clears the whole overview when %s refuses a refresh", async endpoint => {
    renderPage("/settings/access?member=u-mel")
    await within(await region("Mel Member")).findByText("Run routines")
    denied = endpoint
    act(() => { window.dispatchEvent(new Event("focus")) })
    await screen.findByRole("button", { name: "Retry" })
    expect(screen.queryByRole("region", { name: /^Access of/ })).toBeNull()
    expect(screen.queryByText("Mel Member")).toBeNull()
    expect(screen.queryByText(TRUSTED)).toBeNull()
  })

  it("shows every share with the server's own state and reason", async () => {
    effective = () => ok(guest([
      { kind: "agent", id: "a1", name: "Scout", operation: "chat", state: "conditional", reason: "Chat granted for this agent." },
      { kind: "agent", id: "a1", name: "Scout", operation: "discover", state: "allowed", reason: "explicit_resource_grant" },
      { kind: "project", id: "p-gone", operation: "read", state: "denied", reason: "resource_unavailable" },
      { kind: "agent", id: "a2", name: "Later", operation: "run", state: "paused", reason: "A state this build does not know." },
    ]))
    renderPage("/settings/access?member=u-gus")
    const rows = within(await screen.findByRole("list", { name: "Individual shares" })).getAllByRole("listitem")
    expect(rows.map((r) => r.textContent)).toEqual([
      "Agent · Scout · Chat with itChat granted for this agent.With conditions",
      "Agent · Scout · Find itShared with them directly.Allowed",
      "Project · p-gone · Read itThe server reports this share as unavailable.Not allowed",
      "Agent · Later · Run itA state this build does not know.paused",
    ])
  })

  it("removes a withdrawn crew share on focus and keeps the Guest's separate Chat share", async () => {
    const chat = { kind: "agent", id: "a1", name: "Scout", operation: "chat", state: "conditional", reason: "Chat granted for this agent." }
    const crew = { kind: "crew", id: "c1", name: "Engineering", operation: "use", state: "allowed", reason: "Crew Use includes Chat and Run." }
    effective = () => ok(guest([crew, chat]))
    renderPage("/settings/access?member=u-gus")
    expect(await screen.findByText("Crew · Engineering · Use it")).toBeInTheDocument()
    expect(screen.getByText(crew.reason)).toBeInTheDocument()

    effective = () => ok({ ...guest([chat]), revision: 2 })
    act(() => { window.dispatchEvent(new Event("focus")) })
    await waitFor(() => {
      const shares = within(screen.getByRole("list", { name: "Individual shares" }))
      expect(shares.getAllByRole("listitem")).toHaveLength(1)
      expect(shares.getByText("Agent · Scout · Chat with it")).toBeInTheDocument()
      expect(shares.getByText("With conditions")).toBeInTheDocument()
    })
    expect(screen.queryByText(crew.reason)).toBeNull()

    effective = () => ok({ ...guest([]), revision: 3 })
    act(() => { window.dispatchEvent(new Event("focus")) })
    expect(await screen.findByText("Nothing is shared with this Guest.")).toBeInTheDocument()
    expect(screen.queryByRole("list", { name: "Individual shares" })).toBeNull()
  })

  it("says a Guest without shares has none, and does not list stored abilities as theirs", async () => {
    effective = () => ok(guest([]))
    renderPage("/settings/access?member=u-gus")
    const card = await region("Gus Guest")
    expect(within(card).getByText("Nothing is shared with this Guest.")).toBeInTheDocument()
    expect(within(card).getByText(GUEST)).toBeInTheDocument()
    expect(within(card).queryByText("Abilities")).toBeNull()
  })

  it("shows no access at all when the check fails, and checks again on request", async () => {
    effective = () => refused(404)
    renderPage("/settings/access?member=u-mel")
    expect(await screen.findByText("Couldn’t check access in this workspace")).toBeInTheDocument()
    expect(screen.queryByRole("region", { name: /^Access of/ })).toBeNull()
    effective = () => ok(answer("mel"))
    fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    await region("Mel Member")
  })

  it("never shows an answer about another membership", async () => {
    effective = () => ok(answer("ada"))
    renderPage("/settings/access?member=u-mel")
    expect(await screen.findByText("Couldn’t check access in this workspace")).toBeInTheDocument()
  })

  it("says it is loading, and says when a linked person is not here", async () => {
    effective = () => new Promise(() => {})
    renderPage("/settings/access?member=u-mel")
    await waitFor(() => expect(document.querySelector("[data-state=loading]:not([data-quiet])")).not.toBeNull())
    cleanup()
    renderPage("/settings/access?member=u-gone")
    expect(await screen.findByText("This person is not in this workspace")).toBeInTheDocument()
  })
})
