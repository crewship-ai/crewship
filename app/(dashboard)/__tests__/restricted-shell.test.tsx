// #2861 — a restricted account must get a shell that only talks to the
// restricted allowlist (internal/api/restricted_access.go). Every request the
// dashboard layout makes is recorded and judged by the same rule the server
// applies (lib/__tests__/restricted-route-oracle.ts reads the Go source).
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { useState } from "react"
import { act, render, screen, within, fireEvent } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"

import { serverAllowsRestricted } from "@/lib/__tests__/restricted-route-oracle"

const requests: string[] = []
let workspacesPayload: unknown = []
let workspacesPending = false
let workspacesStatus = 200

function respond(status: number, body: unknown = {}): Response {
  return { ok: status >= 200 && status < 300, status, headers: new Headers(), json: async () => body } as unknown as Response
}

vi.mock("@/lib/api-fetch", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-fetch")>()
  return {
    ...actual,
    apiFetch: vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      requests.push(`${(init?.method ?? "GET").toUpperCase()} ${url}`)
      if (url.split("?")[0] === "/api/v1/workspaces" && (init?.method ?? "GET") === "GET") {
        if (workspacesPending) return new Promise<Response>(() => {})
        return respond(workspacesStatus, workspacesPayload)
      }
      // Everything else: what the restricted allowlist answers.
      return respond(404, { error: "Resource not found" })
    }),
  }
})

vi.mock("@/hooks/use-auth", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/use-auth")>()
  const session = { user: { id: "u-1", name: "Rita Restricted", email: "rita@example.test", avatar_url: "", is_instance_admin: false }, expires: "2099-01-01" }
  return {
    ...actual,
    useSession: () => ({ data: session, status: "authenticated" }),
    useSessionSafe: () => ({ data: session, status: "authenticated" }),
    useAuth: () => ({ session, status: "authenticated", signIn: vi.fn(), signOut: vi.fn(), refresh: vi.fn() }),
    useIsInstanceAdmin: () => false,
  }
})

let mobile = false
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => mobile }))

// The screen the shell is on, and where it was sent: the restricted shell
// renders only the surfaces the server lists for the session.
const nav = vi.hoisted(() => ({ pathname: "/chat", replace: vi.fn() }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: nav.replace, prefetch: vi.fn(), back: vi.fn(), forward: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => nav.pathname,
}))

const sockets: string[] = []
class RecordingWebSocket {
  static OPEN = 1
  readyState = 0
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: (() => void) | null = null
  constructor(url: string) { sockets.push(url) }
  send() {}
  close() {}
}

import DashboardLayout from "../layout"
import RoutinesPage from "../routines/page"
import { SettingsLayout } from "@/components/features/settings/settings-layout"
import { _resetWorkspaceStoreForTests, refreshWorkspaceSettings } from "@/hooks/use-workspace"

// As internal/api/restricted_directory.go answers a restricted account: every
// row carries the session-wide surfaces derived from the allowlist.
const SURFACES = ["chat", "routines", "pages", "account_security"]
const RESTRICTED_A = { id: "ws-a", name: "Alpha", slug: "alpha", currentUserRole: "MEMBER", current_user_role: "MEMBER", currentUserAccessMode: "restricted", restricted_session: true, restricted_surfaces: SURFACES }
const TRUSTED_B = { id: "ws-b", name: "Beta", slug: "beta", currentUserRole: "MEMBER", current_user_role: "MEMBER", currentUserAccessMode: "trusted", restricted_session: true, restricted_surfaces: SURFACES }

function mount(children: React.ReactNode = <div data-testid="page">page</div>) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <DashboardLayout>{children}</DashboardLayout>
    </QueryClientProvider>,
  )
}

async function settle(ms: number) {
  await act(async () => { await new Promise((r) => setTimeout(r, ms)) })
}

function forbidden(): string[] {
  return requests.filter((r) => {
    const space = r.indexOf(" ")
    return !serverAllowsRestricted(r.slice(0, space), r.slice(space + 1))
  })
}

beforeEach(() => {
  _resetWorkspaceStoreForTests()
  requests.length = 0
  sockets.length = 0
  workspacesPayload = [RESTRICTED_A]
  workspacesPending = false
  workspacesStatus = 200
  mobile = false
  nav.pathname = "/chat"
  nav.replace.mockReset()
  globalThis.WebSocket = RecordingWebSocket as unknown as typeof WebSocket
  ;(localStorage.getItem as ReturnType<typeof vi.fn>).mockImplementation(() => null)
})

const NativeWebSocket = globalThis.WebSocket
afterEach(() => {
  globalThis.WebSocket = NativeWebSocket
})

describe("dashboard shell for a restricted account (#2861)", () => {
  it("tells a Guest with nothing to open so at the root, instead of opening Settings", async () => {
    workspacesPayload = [{ ...RESTRICTED_A, restricted_surfaces: ["account_security"] }]
    nav.pathname = "/"
    mount()
    expect(await screen.findByRole("heading", { name: "There is nothing for you to open yet" })).toBeInTheDocument()
    // The same answer comes for a Guest who was given only a crew.
    expect(screen.queryByText(/nothing is shared/i)).toBeNull()
    expect(screen.getByRole("link", { name: "Account settings" })).toHaveAttribute("href", "/settings")
    expect(screen.queryByTestId("page")).toBeNull()
    expect(nav.replace).not.toHaveBeenCalled()
    expect(forbidden()).toEqual([])
  })

  it("sends no request outside the restricted allowlist, opens no socket and shows no reconnect banner", async () => {
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    // The realtime banner appears after 3 s of "disconnected"; wait past it.
    await settle(3500)
    expect(forbidden()).toEqual([])
    expect(requests.some((r) => r.includes("/ws-token"))).toBe(false)
    expect(sockets).toEqual([])
    expect(screen.queryByText(/Reconnecting|Connection lost/)).toBeNull()
  })

  it("opens the Crewship sail and About without a request outside the allowlist (#5552)", async () => {
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    // No bells, so only the sail's own rule divides the bar.
    const bar = screen.getByRole("banner")
    expect(bar.querySelectorAll("span.h-5.w-px")).toHaveLength(1)
    fireEvent.click(await within(bar).findByTestId("crewship-trigger"))
    fireEvent.click(await screen.findByRole("button", { name: "About Crewship" }))
    expect(await screen.findByRole("dialog", { name: "About Crewship" })).toBeInTheDocument()
    await settle(50)
    expect(forbidden()).toEqual([])
    expect(requests.some((r) => r.includes("/system/version") || r.includes("/system/license"))).toBe(false)
  })

  it("keeps the mounted draft unavailable through an empty directory and failed Retry", async () => {
    function Draft() {
      const [value,setValue]=useState("")
      return <input data-testid="local-draft" value={value} onChange={event=>setValue(event.target.value)}/>
    }
    mount(<Draft/>)
    const input=await screen.findByTestId("local-draft")
    fireEvent.change(input,{target:{value:"preserved draft"}})
    workspacesPayload=[]
    await act(async()=>{await refreshWorkspaceSettings()})
    expect(screen.getByRole("dialog",{name:"Alpha is unavailable"})).toBeInTheDocument()
    workspacesStatus=500
    await act(async()=>{await refreshWorkspaceSettings()})
    expect(screen.getByRole("dialog",{name:"Alpha is unavailable"})).toBeInTheDocument()
    expect(screen.getByTestId("local-draft")).toBe(input)
    workspacesStatus=200
    workspacesPayload=[RESTRICTED_A]
    await act(async()=>{await refreshWorkspaceSettings()})
    expect(screen.getByTestId("local-draft")).toHaveValue("preserved draft")
    expect(screen.getByTestId("local-draft")).toBe(input)
  })

  it("sends nothing but the workspace list while the access mode is still loading", async () => {
    workspacesPending = true
    mount()
    await settle(1000)
    expect(requests).toEqual(["GET /api/v1/workspaces"])
    expect(sockets).toEqual([])
    expect(screen.queryByTestId("page")).toBeNull()
    expect(screen.queryByText("Chat isn’t part of your access")).toBeNull()
  })

  it("stays restricted in a workspace where the membership is trusted (mixed membership)", async () => {
    workspacesPayload = [RESTRICTED_A, TRUSTED_B]
    ;(localStorage.getItem as ReturnType<typeof vi.fn>).mockImplementation(() => "ws-b")
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    await settle(800)
    expect(forbidden()).toEqual([])
    expect(sockets).toEqual([])
  })

  it("keeps the phone tab bar off the inbox count", async () => {
    mobile = true
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    await settle(800)
    expect(forbidden()).toEqual([])
  })

  it("renders the private routines surface in a trusted workspace of a restricted account", async () => {
    workspacesPayload = [RESTRICTED_A, TRUSTED_B]
    ;(localStorage.getItem as ReturnType<typeof vi.fn>).mockImplementation(() => "ws-b")
    nav.pathname = "/routines"
    mount(<RoutinesPage />)
    expect(await screen.findByText("Private routines")).toBeInTheDocument()
    await settle(800)
    expect(forbidden()).toEqual([])
  })

  it("offers only the server's surfaces in the sidebar and phone sheet", async () => {
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    for (const name of ["Chat", "Routines", "Artifacts", "Settings"]) {
      expect(screen.getAllByRole("link", { name }).length).toBeGreaterThan(0)
    }
    // #5132: their Artifacts is /artifacts; /pages only redirects.
    for (const link of screen.getAllByRole("link", { name: "Artifacts" })) {
      expect(link).toHaveAttribute("href", "/artifacts")
    }
    for (const name of ["Dashboard", "Inbox", "Issues", "Activity", "Crews", "Skills", "Credentials", "Integrations"]) {
      expect(screen.queryByRole("link", { name })).toBeNull()
    }
  })

  it.each(["/pages", "/pages/brief", "/artifacts", "/artifacts/page-brief"])("requires the server's pages permission for the Artifacts surface at %s", async (pathname) => {
    workspacesPayload = [{ ...RESTRICTED_A, restricted_surfaces: SURFACES.filter(surface => surface !== "pages") }]
    nav.pathname = pathname
    mount()
    expect(await screen.findByText("Artifacts isn’t part of your access")).toBeInTheDocument()
    expect(screen.queryByText(/\bPages?\b/)).toBeNull()
    expect(screen.queryByRole("link", { name: "Artifacts" })).toBeNull()
    expect(screen.queryByTestId("page")).toBeNull()
    expect(forbidden()).toEqual([])
  })

  // #5132: with the surface, /artifacts is the screen and old /pages addresses
  // mount only so that their route can move them there.
  it.each(["/artifacts", "/artifacts/page-brief", "/pages", "/pages/brief", "/pages/craft/editor"])("mounts %s for the pages surface", async (pathname) => {
    nav.pathname = pathname
    mount()
    expect(await screen.findByTestId("page")).toBeInTheDocument()
    expect(screen.queryByText(/isn’t part of your access$/)).toBeNull()
    expect(forbidden()).toEqual([])
  })

  it.each(["/pagesx", "/artifactsx", "/page"])("does not widen %s beyond the surface boundary", async (pathname) => {
    nav.pathname = pathname
    mount()
    await settle(200)
    expect(screen.queryByTestId("page")).toBeNull()
  })

  it("keeps only allowed tabs in the phone tab bar", async () => {
    mobile = true
    mount()
    const bar = await screen.findByRole("navigation", { name: "Primary" })
    // Home leads to the session's own home, Chat (SHL-07 / DSH-02), and Chat
    // is not offered a second time.
    expect(within(bar).getByRole("link", { name: "Home" })).toHaveAttribute("href", "/chat")
    expect(within(bar).queryByRole("link", { name: "Chat" })).toBeNull()
    expect(within(bar).queryByRole("link", { name: "Dashboard" })).toBeNull()
    expect(within(bar).queryByRole("link", { name: "Inbox" })).toBeNull()
  })

  it("mounts only the exact known-project management boundary without Issues discovery", async () => {
    workspacesPayload = [{ ...RESTRICTED_A, restricted_surfaces: ["account_security"] }]
    nav.pathname = "/issues/manage"
    mount(<div data-testid="known-project-boundary">Known project access check</div>)
    expect(await screen.findByTestId("known-project-boundary")).toBeInTheDocument()
    expect(screen.queryByRole("link", { name: "Issues" })).toBeNull()
    expect(forbidden()).toEqual([])
  })

  // Harbor 2: a known path outside the access says so (G03); a path the app
  // has no page for is the not-found state. Neither mounts the screen.
  it.each([
    ["/issues", /isn’t part of your access$/],
    ["/issues/manage/other", "Not found"],
    ["/issues/manage-all", /isn’t part of your access$/],
  ] as const)("does not widen adjacent management path %s", async (pathname, copy) => {
    workspacesPayload = [{ ...RESTRICTED_A, restricted_surfaces: ["account_security"] }]
    nav.pathname = pathname
    mount()
    expect((await screen.findAllByText(copy)).length).toBeGreaterThan(0)
    expect(screen.queryByTestId("page")).toBeNull()
    expect(forbidden()).toEqual([])
  })

  it("shows the unavailable page for a forbidden URL and never mounts the screen", async () => {
    nav.pathname = "/issues"
    mount()
    expect(await screen.findByText("Issues isn’t part of your access")).toBeInTheDocument()
    expect(screen.queryByTestId("page")).toBeNull()
    expect(screen.getByRole("link", { name: "Go to Chat" })).toHaveAttribute("href", "/chat")
    await settle(300)
    expect(forbidden()).toEqual([])
  })

  it("sends the root to chat", async () => {
    nav.pathname = "/"
    mount()
    await settle(300)
    expect(nav.replace).toHaveBeenCalledWith("/chat")
    expect(screen.queryByTestId("page")).toBeNull()
  })

  it("fails closed when a restricted row carries no surfaces", async () => {
    workspacesPayload = [{ ...RESTRICTED_A, restricted_surfaces: undefined }]
    mount()
    expect(await screen.findByText("Chat isn’t part of your access")).toBeInTheDocument()
    expect(screen.queryByTestId("page")).toBeNull()
  })

  it("does not mount trusted Settings while account access is loading or failed", async () => {
    nav.pathname = "/settings"
    workspacesPayload = []
    workspacesStatus = 503
    mount(<SettingsLayout />)
    await settle(300)
    expect(screen.queryByRole("textbox", {name: "Full name"})).toBeNull()
    expect(screen.queryByText("Couldn’t load settings")).toBeNull()
    expect(requests.filter(path => /workspaces\/[^?]+/.test(path))).toEqual([])
    workspacesStatus = 200
    workspacesPayload = [RESTRICTED_A]
    await act(async () => { await refreshWorkspaceSettings() })
    expect(await screen.findByText("Account security")).toBeInTheDocument()
    expect(forbidden()).toEqual([])
  })

  it("restricts Settings to account security without forbidden requests", async () => {
    nav.pathname = "/settings"
    mount(<SettingsLayout />)
    expect(await screen.findByText("Account security")).toBeInTheDocument()
    await settle(500)
    // The same 820 px column every Settings section has (v67 `.settings`).
    const col = document.querySelector("[data-slot=settings-page-head]")!.closest("div.mx-auto")!
    expect(col.className.split(" ")).toContain("max-w-[820px]")
    expect(screen.getByRole("button", { name: /New token/ })).toBeEnabled()
    // Profile picture and name are not editable; the password is.
    expect(screen.queryByRole("button", { name: "Upload" })).toBeNull()
    expect(screen.queryByRole("textbox", { name: "Full name" })).toBeNull()
    expect(screen.getAllByRole("button", { name: "Change" })).toHaveLength(1)
    // Sessions and token revoke live in their own section now; the
    // restricted page still shows them under the password.
    expect(screen.getByRole("region", { name: /CLI tokens/ })).toBeInTheDocument()
    expect(forbidden()).toEqual([])
  })
})
