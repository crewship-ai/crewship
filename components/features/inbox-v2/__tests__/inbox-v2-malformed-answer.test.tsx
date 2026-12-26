import { afterEach, expect, it, vi } from "vitest"
import { cleanup, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"

// A 200 whose body has no list of rows is a failed read, not an empty inbox.

const inbox = vi.hoisted(() => ({ body: {} as unknown }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => "/inbox",
}))
vi.mock("@/lib/api-fetch", () => ({
  apiFetch: vi.fn(async (url: string) => new Response(JSON.stringify(
    /\/api\/v1\/inbox\?/.test(url) ? inbox.body : /\/api\/v1\/approvals\?/.test(url) ? { rows: [], status: "all", count: 0, has_more: false } : [],
  ))),
}))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role: "OWNER" }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeStatusSafe: () => "connected" }))
vi.mock("@/components/features/inbox/use-inbox-lookup", () => ({
  useInboxLookup: () => ({ crewById: new Map(), agentBySlug: new Map(), agentById: new Map(), ready: true }),
}))

import { InboxV2 } from "../inbox-v2"

const show = () => render(
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><InboxV2 /></QueryClientProvider>,
)
afterEach(cleanup)

it("says the inbox could not load, never that nothing waits", async () => {
  inbox.body = {}
  show()
  expect(await screen.findByText("The inbox could not load")).toBeInTheDocument()
  expect(screen.queryByText(/Nothing waits for you/)).toBeNull()
})

it.each([[[]], [null]])("still says nothing waits when the server answers rows: %j", async (rows) => {
  inbox.body = { rows, count: 0, unread_count: 0, has_more: false }
  show()
  expect(await screen.findByRole("heading", { name: "Nothing waits for you" })).toBeInTheDocument()
})
