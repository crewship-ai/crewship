import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))

import { ShareContentAccess } from "../sharing/share-content-access"

const FLORA = { agent_id: "a1", name: "Flora", granted_at: "2026-12-22T10:00:00Z", blocked: false }
const ended = (reason: string) => ({ can_allow: true, agents: [], ended: [{ agent_id: "a1", name: "Flora", ended_at: "2026-12-22T11:00:00Z", reason, owner: "Jana" }] })
const mount = () => render(<QueryClientProvider client={new QueryClient()}><ShareContentAccess workspaceId="w" slug="@p1" /></QueryClientProvider>)

beforeEach(() => { request.mockReset() })
afterEach(cleanup)

it.each([
  ["nobody was ever allowed", { can_allow: true, agents: [], ended: [] }, 200],
  ["the person may not see it", { error: "no" }, 403],
])("is absent when %s", async (_, body, status) => {
  request.mockResolvedValue(Response.json(body, { status: status as number }))
  const { container } = mount()
  await waitFor(() => expect(request).toHaveBeenCalled())
  await new Promise(resolve => setTimeout(resolve, 0))
  expect(container).toBeEmptyDOMElement()
})

it("ends one agent's permission", async () => {
  request.mockImplementation(async (_: string, init?: RequestInit) => Response.json(init?.method === "DELETE" ? ended("withdrawn") : { can_allow: true, agents: [FLORA], ended: [] }))
  mount()
  fireEvent.click(await screen.findByRole("button", { name: "Stop Flora" }))
  expect(await screen.findByText("Removed.")).toBeInTheDocument()
  const [path] = request.mock.calls.find(([, init]) => init?.method === "DELETE")!
  expect(path).toBe("/api/v1/pages/%40p1/artifact/content-access?workspace_id=w&agent_id=a1")
})

it("says why a permission stopped or waits", async () => {
  request.mockResolvedValue(Response.json({ ...ended("owner_changed"), agents: [{ ...FLORA, agent_id: "a2", name: "Fern", blocked: true }] }))
  mount()
  expect(await screen.findByText("Stopped: Jana no longer owns this page.")).toBeInTheDocument()
  expect(screen.getByText(/doesn’t allow this agent’s crew/)).toBeInTheDocument()
})

it.each([
  ["agent_removed", "Stopped: Flora was removed."],
  ["agent_moved", "Stopped: Flora moved to another crew."],
  ["restored", "Stopped: this workspace was restored from a backup."],
])("gives the true reason for %s", async (reason, said) => {
  request.mockResolvedValue(Response.json(ended(reason)))
  mount()
  expect(await screen.findByText(said)).toBeInTheDocument()
})

it("checks current access after losing the removal reply", async () => {
  request.mockResolvedValueOnce(Response.json({ can_allow: true, agents: [FLORA], ended: [] }))
    .mockRejectedValueOnce(new TypeError("offline"))
    .mockResolvedValueOnce(Response.json(ended("withdrawn")))
  mount()
  fireEvent.click(await screen.findByRole("button", { name: "Stop Flora" }))
  expect(await screen.findByRole("alert")).toHaveTextContent(/couldn’t confirm/i)
  expect(await screen.findByText("Removed.")).toBeInTheDocument()
})
