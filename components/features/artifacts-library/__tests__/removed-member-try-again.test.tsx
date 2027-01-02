import { act, renderHook, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...(await original<object>()), apiFetch }))
vi.mock("@/hooks/use-auth", async original => ({ ...(await original<object>()), useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }), useSession: () => ({ status: "authenticated", data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-realtime", async original => ({ ...(await original<object>()), useRealtimeEvent: () => {} }))
import { usePages } from "@/hooks/use-pages"
import { useArtifactAccess } from "../use-artifact-access"
import { useTryAgain } from "../use-try-again"

let catalog = 200, page = 200
beforeEach(() => { catalog = 200; page = 200; apiFetch.mockReset(); apiFetch.mockImplementation(async (url: string) => {
  const one = /\/pages\/[^?]/.test(url), status = one ? page : catalog
  return new Response(JSON.stringify(status !== 200 ? { error: "no" } : one ? { slug: "brief" } : [{ id: "p1", slug: "brief", name: "Brief" }]), { status, headers: { "Content-Type": "application/json" } })
}) })
/** The same wiring as artifacts-library.tsx, with the app's own query options (components/providers.tsx). */
function show() {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: 30_000, refetchOnWindowFocus: false, retry: false } } })
  return renderHook(() => {
    const { pages, loading, error, refresh } = usePages("w")
    const selected = pages.length > 0
    const access = useArtifactAccess("w", "@p1", !selected && !loading, Boolean(error))
    const answered = !selected && access !== "ok" && access !== "unknown"
    return { refresh, tryAgain: useTryAgain("w", refresh), screen: loading ? "loading" : error && !selected && !answered ? "try again" : selected ? "artifact" : access }
  }, { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
}
const settle = () => act(async () => { await new Promise(done => setTimeout(done, 60)) })

it("a removed member is told so", async () => {
  const { result } = show()
  await waitFor(() => expect(result.current.screen).toBe("artifact"))
  catalog = page = 403
  act(() => result.current.refresh())
  await waitFor(() => expect(result.current.screen).toBe("denied"))
})
it("an outage keeps the open artifact and is no refusal", async () => {
  const { result } = show()
  await waitFor(() => expect(result.current.screen).toBe("artifact"))
  catalog = page = 503
  act(() => result.current.refresh()); await settle()
  expect(result.current.screen).toBe("artifact")
})
it("removed, and the artifact's own read failed once: Try again asks it again", async () => {
  const { result } = show()
  await waitFor(() => expect(result.current.screen).toBe("artifact"))
  catalog = 403; page = 503
  act(() => result.current.refresh())
  await waitFor(() => expect(result.current.screen).toBe("try again"))
  page = 403
  act(() => result.current.tryAgain()); await settle()
  expect(result.current.screen).toBe("denied")
})
it("opened in an outage, removed meanwhile: Try again says no access", async () => {
  catalog = page = 503
  const { result } = show()
  await waitFor(() => expect(result.current.screen).toBe("try again")); await settle()
  catalog = page = 403
  act(() => result.current.tryAgain()); await settle()
  expect(result.current.screen).toBe("denied")
})
it("taken back into the workspace: the artifact opens again", async () => {
  const { result } = show()
  await waitFor(() => expect(result.current.screen).toBe("artifact"))
  catalog = page = 403
  act(() => result.current.refresh())
  await waitFor(() => expect(result.current.screen).toBe("denied"))
  catalog = page = 200
  act(() => result.current.refresh())
  await waitFor(() => expect(result.current.screen).toBe("artifact"))
})
