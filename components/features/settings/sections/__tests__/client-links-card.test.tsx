import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const mocks = vi.hoisted(() => ({ fetch: vi.fn(), role: "ADMIN" }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: mocks.fetch }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: mocks.role }) }))
import { ClientLinksCard, PublicLinksCard } from "../client-links-card"

const show = () => render(<QueryClientProvider client={new QueryClient()}><ClientLinksCard workspaceId="ws" /></QueryClientProvider>)
let saved = 200
beforeEach(() => {
  mocks.role = "ADMIN"; saved = 200
  mocks.fetch.mockReset().mockImplementation(async (_url: string, init?: RequestInit) => init?.method === "PUT" ? new Response("{}", { status: saved }) : Response.json([{ key: "artifact_client_links", enabled: false }, { key: "artifact_public_links", enabled: false }]))
})
afterEach(cleanup)
const puts = () => mocks.fetch.mock.calls.filter(([, init]) => init?.method === "PUT")

it("turns client links on for this workspace only", async () => {
  show()
  const button = await screen.findByRole("switch")
  expect(button).not.toBeChecked()
  fireEvent.click(button)
  await waitFor(() => expect(button).toBeChecked())
  expect(puts().map(([url, init]) => [url, init.body])).toEqual([["/api/v1/feature-flags/artifact_client_links/override?workspace_id=ws", '{"enabled":true}']])
})

it("turns public links on by their own switch", async () => {
  render(<QueryClientProvider client={new QueryClient()}><PublicLinksCard workspaceId="ws" /></QueryClientProvider>)
  fireEvent.click(await screen.findByRole("switch", { name: "Let owners of Apps make them public" }))
  await waitFor(() => expect(puts().map(([url]) => url)).toEqual(["/api/v1/feature-flags/artifact_public_links/override?workspace_id=ws"]))
})

it("stays as it was when the server refuses", async () => {
  saved = 500
  show()
  fireEvent.click(await screen.findByRole("switch"))
  expect(await screen.findByText("Nothing was changed. Try again.")).toBeInTheDocument()
  expect(screen.getByRole("switch")).not.toBeChecked()
})

it("only shows the state to a member", async () => {
  mocks.role = "MEMBER"
  show()
  expect(await screen.findByRole("switch")).toBeDisabled()
})

it("is not there on a server without client links", async () => {
  mocks.fetch.mockImplementation(async () => Response.json([]))
  const { container } = show()
  await waitFor(() => expect(mocks.fetch).toHaveBeenCalled())
  await new Promise(resolve => setTimeout(resolve, 20))
  expect(container.innerHTML).toBe("")
})
