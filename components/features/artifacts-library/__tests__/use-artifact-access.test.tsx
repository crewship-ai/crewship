import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { renderHook, waitFor } from "@testing-library/react"
import type { ReactNode } from "react"
import { beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated" }) }))

import { useArtifactAccess } from "../use-artifact-access"

const probe = () => {
  const client = new QueryClient()
  return renderHook(() => useArtifactAccess("ws1", "@page1", true), { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
}

beforeEach(() => apiFetch.mockReset())

it("says a file attached to a chat is one instead of loading it forever", async () => {
  apiFetch.mockResolvedValue(new Response(JSON.stringify({ slug: "chat-page1" }), { status: 200 }))
  const { result } = probe()
  expect(result.current).toBe("loading")
  await waitFor(() => expect(result.current).toBe("chatfile"))
})

it("keeps waiting for an artifact the catalog does not list yet", async () => {
  apiFetch.mockResolvedValue(new Response(JSON.stringify({ slug: "price-list" }), { status: 200 }))
  const { result } = probe()
  await waitFor(() => expect(apiFetch).toHaveBeenCalled())
  await new Promise(done => setTimeout(done, 20))
  expect(result.current).toBe("loading")
})

it.each([[401, "signedout"], [403, "denied"], [404, "missing"], [500, "unknown"]])("answers %i with %s", async (status, access) => {
  apiFetch.mockResolvedValue(new Response("{}", { status }))
  const { result } = probe()
  await waitFor(() => expect(result.current).toBe(access))
})

it("does not wait for a catalog that failed", async () => {
  apiFetch.mockResolvedValue(new Response(JSON.stringify({ slug: "price-list" }), { status: 200 }))
  const client = new QueryClient()
  const { result } = renderHook(() => useArtifactAccess("ws1", "@page1", true, true), { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
  expect(result.current).toBe("loading")
  await waitFor(() => expect(result.current).toBe("ok"))
})
