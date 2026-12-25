// An older /artifacts/<slug> becomes /artifacts/<id> while its artifact is already on the screen.
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { useEffect, useState, useSyncExternalStore } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const router = vi.hoisted(() => ({ heard: new Set<() => void>(), navigated: [] as string[], mounted: 0 }))
vi.mock("next/navigation", () => {
  const heard = (listen: () => void) => { router.heard.add(listen); return () => { router.heard.delete(listen) } }
  const go = (href: string) => { router.navigated.push(href); window.history.replaceState(null, "", href) }
  const params = new URLSearchParams("workspace_id=ws1"), hooks = { replace: go, push: go }
  return { useSearchParams: () => params, useRouter: () => hooks, usePathname: () => useSyncExternalStore(heard, () => window.location.pathname) }
})
vi.mock("next/dynamic", () => ({ default: () => () => null }))
vi.mock("@/lib/api-fetch", async original => ({ ...(await original<object>()), apiFetch: async () => Response.json({ error: "artifact not found" }, { status: 404 }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))
vi.mock("@/hooks/use-page-workspace", () => ({ usePageWorkspace: () => ({ workspaceId: "ws1", loading: false, linkUnavailable: false }) }))
vi.mock("@/hooks/use-access-mode", () => ({ useAccessMode: () => "trusted" }))
vi.mock("@/components/features/restricted/access-notice", () => ({ useAccessContext: () => ({}) }))
vi.mock("@/components/features/artifacts-library/restricted-artifacts", () => ({ RestrictedArtifacts: () => null }))
vi.mock("@/components/features/artifacts-library/later", () => ({ LaterArtifactDetail: { start: async () => {} } }))
vi.mock("@/components/features/artifacts-library/artifacts-library", () => ({
  // Like the library: the open App is there at once, and the address moves to its ID right after.
  ArtifactsLibrary: ({ item, onCanonical }: { item: string; onCanonical: (id: string) => void }) => {
    useEffect(() => { if (item === "showroom") onCanonical("cmabcdefghijklmnopqrstuv") }, [item]) // eslint-disable-line react-hooks/exhaustive-deps
    return <App item={item} />
  },
}))
function App({ item }: { item: string }) {
  const [tab, setTab] = useState("Overview")
  useEffect(() => { router.mounted++ }, [])
  return <div data-testid="app" data-item={item}><button onClick={() => setTab("Orders")}>Orders</button><p>{tab}</p></div>
}

import ArtifactRoute from "../[id]/page"

const original = window.history.replaceState
beforeEach(() => {
  router.navigated = []; router.mounted = 0
  original.call(window.history, null, "", "/artifacts/showroom?workspace_id=ws1")
  // The router hears an address written by the page, as Next does.
  window.history.replaceState = function (...args) { original.apply(window.history, args); queueMicrotask(() => router.heard.forEach(listen => listen())) }
})
afterEach(() => { cleanup(); window.history.replaceState = original })

it("draws the App once and keeps a click made before the address changed", async () => {
  render(<QueryClientProvider client={new QueryClient()}><ArtifactRoute /></QueryClientProvider>)
  // Pressed in the same moment the App appears.
  const pressed = await waitFor(() => { const button = screen.getByRole("button", { name: "Orders" }); fireEvent.click(button); return button })
  await waitFor(() => expect(screen.getByTestId("app").dataset.item).toBe("cmabcdefghijklmnopqrstuv"))
  expect(window.location.pathname + window.location.search).toBe("/artifacts/cmabcdefghijklmnopqrstuv?workspace_id=ws1")
  expect(router.mounted).toBe(1)
  expect(pressed.isConnected).toBe(true)
  expect(screen.getByText("Orders", { selector: "p" })).toBeInTheDocument()
  // A navigation loads the page again in the exported build.
  expect(router.navigated).toEqual([])
})
