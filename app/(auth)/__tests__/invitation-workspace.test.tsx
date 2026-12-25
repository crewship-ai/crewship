import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { RestrictedArtifacts } from "@/components/features/artifacts-library/restricted-artifacts"
import { usePageCatalogWindow } from "@/hooks/use-pages"
import { _resetWorkspaceStoreForTests, useWorkspace } from "@/hooks/use-workspace"
import DashboardLayout from "@/app/(dashboard)/layout"
import JoinPage from "../join/page"
import LoginPage from "../login/page"

const stubs = vi.hoisted(() => ({
  router: { replace: vi.fn(), push: vi.fn() }, accept: vi.fn(), fetch: vi.fn(),
  success: vi.fn(), warning: vi.fn(), signIn: vi.fn(),
}))
vi.mock("next/navigation", () => ({
  useRouter: () => stubs.router, useSearchParams: () => new URLSearchParams(location.search), usePathname: () => location.pathname,
}))
vi.mock("@/lib/server-base", () => ({ serverFetch: (url: string, init?: RequestInit) => url === "/api/v1/system/setup-status" ? Promise.resolve(Response.json({ needs_bootstrap: false })) : stubs.accept(url, init) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: stubs.fetch }))
vi.mock("@/lib/toast", () => ({ toast: { success: stubs.success, warning: stubs.warning } }))
vi.mock("@/hooks/use-auth", () => ({
  useAuth: () => ({ signIn: stubs.signIn }),
  useSession: () => ({ status: "authenticated", data: { user: { id: "reader" } } }),
  useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "reader" } } }),
}))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeChannelSafe: vi.fn(), useRealtimeEventSafe: vi.fn(), useRealtimeStatusSafe: () => "disconnected" }))

// Keep the surrounding shell at its loading boundary. DashboardLayout still
// binds the authenticated account and reads the real workspace store.
vi.mock("@/hooks/use-access-mode", () => ({
  useAccessMode: () => "loading", useTrustedWorkspaceId: () => null, useAccessModeWatcher: vi.fn(),
  useRestrictedSurfaces: () => null, ACCESS_RECHECK_MS: 60000,
}))
vi.mock("@/components/layout/app-frame", () => ({ AppFrame: () => <div data-testid="dashboard" /> }))

const old = { id: "old", name: "Other", slug: "old" }
const invited = { id: "invited", name: "Studio", slug: "studio" }
const item = { id: "page-weekly", slug: "weekly", name: "Weekly", owner: "user/owner", shared_version: 2, actions: [] }
const join = "/join#invitation_token=synthetic-proof"
const visit = (url: string) => window.history.replaceState({}, "", url)
const accept = async () => act(async () => { fireEvent.click(screen.getByRole("button", { name: "Accept invitation" })) })

afterEach(() => {
  cleanup()
  _resetWorkspaceStoreForTests()
  vi.resetAllMocks()
  localStorage.clear()
  sessionStorage.clear()
  visit("/")
})

it.each(["guest", "member"])("returns a signed-in %s to the invitation and finds the file in the invited workspace", async role => {
  const guest = role === "guest"
  let joined = false
  stubs.fetch.mockImplementation(async (url: string) => {
    if (url === "/api/v1/workspaces") return Response.json(joined ? [old, { ...invited, currentUserAccessMode: guest ? "restricted" : "trusted" }] : [old])
    if (guest && url === "/api/v1/workspaces/invited/restricted-pages?include_shared=true") return Response.json([item])
    if (!guest && url.startsWith("/api/v1/pages?") && new URL(url, location.origin).searchParams.get("workspace_id") === invited.id) return Response.json([item], { headers: { "X-Total-Count": "1" } })
    throw new Error("Unexpected catalog request")
  })
  stubs.accept.mockResolvedValueOnce(Response.json({}, { status: 401 }))
  visit(join)
  const first = render(<JoinPage />)
  await accept()
  const href = screen.getByRole("link", { name: "Sign in" }).getAttribute("href")!
  expect(href).toBe("/login?redirect=%2Fjoin")
  first.unmount()
  visit(href)
  stubs.signIn.mockResolvedValue({ ok: true })
  const login = render(<LoginPage />)
  fireEvent.change(await screen.findByLabelText(/^Email/), { target: { value: "reader@example.test" } })
  fireEvent.change(screen.getByLabelText(/^Password$/), { target: { value: "synthetic" } })
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }))
  await waitFor(() => expect(stubs.router.push).toHaveBeenCalledWith("/join"))
  login.unmount()
  const storage = new Map([["crewship.workspaceId:reader", old.id]])
  vi.spyOn(localStorage, "getItem").mockImplementation(key => storage.get(key) ?? null)
  vi.spyOn(localStorage, "setItem").mockImplementation((key, value) => { storage.set(key, value) })
  vi.spyOn(localStorage, "removeItem").mockImplementation(key => { storage.delete(key) })
  visit(stubs.router.push.mock.calls[0][0])
  if (guest) stubs.accept.mockResolvedValueOnce(Response.json({ code: "guest_confirmation_required" }, { status: 400 }))
  stubs.accept.mockImplementation(async () => {
    joined = true
    return Response.json({ ok: true, workspace_id: invited.id })
  })
  const page = render(<JoinPage />)
  await accept()
  if (guest) {
    fireEvent.click(screen.getByRole("checkbox"))
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Accept Guest restrictions" })) })
  }
  expect(JSON.parse(stubs.accept.mock.calls.at(-1)![1].body).token).toBe("synthetic-proof")
  expect(stubs.router.replace).toHaveBeenCalledWith("/")
  expect(localStorage.getItem("crewship.workspaceId:reader")).toBe(invited.id)
  expect(stubs.success).toHaveBeenCalledWith(expect.stringContaining("Studio"))
  page.unmount()
  visit("/")
  const dashboard = render(<QueryClientProvider client={new QueryClient()}><DashboardLayout>Home</DashboardLayout></QueryClientProvider>)
  expect(screen.getByTestId("dashboard")).toBeVisible()
  const workspace = renderHook(useWorkspace)
  expect(workspace.result.current.workspaceId).toBe(invited.id)
  dashboard.unmount()
  const workspaceId = workspace.result.current.workspaceId!
  if (guest) {
    render(<RestrictedArtifacts workspaceId={workspaceId} focus={null} hrefFor={slug => "/artifacts/" + slug} homeHref="/artifacts" />)
    expect(await screen.findByRole("link", { name: /Weekly.*Read only/ })).toHaveAttribute("href", "/artifacts/page-weekly?workspace_id=invited")
  } else {
    const client = new QueryClient()
    const catalog = renderHook(() => usePageCatalogWindow(workspaceId, new URLSearchParams(), 0, 50), {
      wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    })
    await waitFor(() => expect(catalog.result.current.pages[0]?.id).toBe(item.id))
  }
  act(() => workspace.result.current.setWorkspaceId(old.id))
  expect(workspace.result.current.workspaceId).toBe(old.id)
  visit(join)
  render(<JoinPage />)
  await accept()
  expect(workspace.result.current.workspaceId).toBe(invited.id)
})

it("names the only workspace after acceptance", async () => {
  stubs.fetch.mockImplementation(async () => Response.json([invited]))
  stubs.accept.mockResolvedValue(Response.json({ ok: true, workspace_id: invited.id }))
  visit(join)
  render(<JoinPage />)
  await accept()
  expect(stubs.success).toHaveBeenCalledWith(expect.stringContaining(invited.name))
  expect(renderHook(useWorkspace).result.current.workspaceId).toBe(invited.id)
})

it("leaves another account in its current workspace", async () => {
  stubs.fetch.mockImplementation(async () => Response.json([old]))
  const workspace = renderHook(useWorkspace)
  await waitFor(() => expect(workspace.result.current.workspaceId).toBe(old.id))
  stubs.accept.mockResolvedValue(Response.json({}, { status: 404 }))
  visit(join)
  render(<JoinPage />)
  await accept()
  expect(screen.getByRole("alert")).toBeVisible()
  expect(workspace.result.current.workspaceId).toBe(old.id)
  expect(stubs.success).not.toHaveBeenCalled()
  expect(stubs.router.replace).not.toHaveBeenCalled()
})


it("keeps the proof on a failed refresh even when the previous directory includes the target", async () => {
  stubs.fetch.mockImplementation(async () => Response.json([old, invited]))
  stubs.accept.mockImplementation(async () => Response.json({ ok: true, workspace_id: invited.id }))
  visit(join)
  const first = render(<JoinPage />)
  await accept()
  first.unmount()
  const workspace = renderHook(useWorkspace)
  act(() => workspace.result.current.setWorkspaceId(old.id))
  stubs.router.replace.mockClear()
  stubs.success.mockClear()
  stubs.fetch.mockResolvedValueOnce(Response.json({}, { status: 503 }))
  visit(join)
  render(<JoinPage />)
  await accept()
  expect(stubs.router.replace).not.toHaveBeenCalled()
  expect(stubs.success).not.toHaveBeenCalled()
  expect(workspace.result.current.workspaceId).toBe(old.id)
  expect(sessionStorage.getItem("crewship.pending-invitation")).toBe("synthetic-proof")
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Retry" })) })
  expect(workspace.result.current.workspaceId).toBe(invited.id)
  expect(sessionStorage.getItem("crewship.pending-invitation")).toBeNull()
  expect(stubs.router.replace).toHaveBeenCalledWith("/")
})
