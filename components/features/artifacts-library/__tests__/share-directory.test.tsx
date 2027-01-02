import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { clearStaleCache } from "@/lib/stale-cache"
import type { LibraryItem } from "../library-items"

const flags = vi.hoisted(() => ({ mock: true, fetch: vi.fn() }))
vi.mock("@/lib/feature-flags", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/feature-flags")>()), artifactsSharingMock: () => flags.mock }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: flags.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))

vi.mock("../sharing/share-address", () => ({ ShareAddress: () => null }))
vi.mock("../sharing/share-content-access", () => ({ ShareContentAccess: () => null }))
const clients = vi.hoisted(() => ({ people: undefined as { clients: { state: string }[] } | undefined }))
vi.mock("../sharing/clients/share-clients", () => ({ ShareClients: () => null, useClientPeople: () => ({ data: clients.people }) }))
const anyone = vi.hoisted(() => ({ state: "off" }))
vi.mock("../sharing/clients/public-link", () => ({ usePublicLink: () => ({ data: anyone }) }))

import { resetSharingMock } from "../sharing/sharing-api"
import { ShareDialog } from "../sharing/share-dialog"

const item = (over: Partial<LibraryItem> = {}): LibraryItem => ({
  slug: "brief", name: "Partner brief", kind: "word", family: "document", sharedVersion: 1, native: true, projectBacked: false,
  empty: false, private: false, ownerLabel: "You", folder: null, updatedAt: null, ...over,
})

beforeEach(() => { clearStaleCache(); resetSharingMock(); localStorage.clear(); flags.mock = true; flags.fetch.mockReset() })
afterEach(cleanup)

const renderDialog = (it: LibraryItem = item()) => render(<QueryClientProvider client={new QueryClient()}>
  <ShareDialog workspaceId="ws1" item={it} open onOpenChange={() => {}} />
</QueryClientProvider>)

it.each(["members", "agents"])("waits for %s and offers a retry without exposing a workspace-only choice", async directory => {
  let fail!: () => void
  let failed = false
  flags.fetch.mockImplementation(async (url: string) => {
    if (!failed && url.includes(directory)) {
      failed = true
      await new Promise<void>(resolve => { fail = resolve })
      return new Response(null, { status: 503 })
    }
    return Response.json(url.includes("members") ? [{ user_id: "u", user: { full_name: "Mira" } }] : [{ id: "a", name: "Scout", slug: "scout" }])
  })
  renderDialog(item({ ownedByMe: true }))
  expect(screen.queryByRole("option", { name: "Everyone in this workspace" })).toBeNull()
  fail()
  const retry = await screen.findByRole("button", { name: "Retry" })
  expect(screen.queryByRole("option", { name: "Everyone in this workspace" })).toBeNull()
  expect(screen.getByRole("region", { name: "People with access" })).toBeInTheDocument()
  fireEvent.click(retry)
  await screen.findByRole("option", { name: "Mira" })
  expect(screen.getByRole("option", { name: "Scout" })).toBeInTheDocument()
  expect(screen.getByRole("option", { name: "Everyone in this workspace" })).toBeInTheDocument()
})

it("distinguishes an empty directory from a failed read", async () => {
  flags.fetch.mockImplementation(async () => Response.json([]))
  renderDialog(item({ ownedByMe: true }))
  await screen.findByText(/No individual people or agents/)
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
  expect(screen.getByRole("option", { name: "Everyone in this workspace" })).toBeInTheDocument()
})
