import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { NetworkAccessRequests, type NetworkRequest } from "../network-access-requests"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetch(...args) }))
vi.mock("@/hooks/use-auth", () => ({
  useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }),
}))

const NOW = Date.now()
const iso = (msAgo: number) => new Date(NOW - msAgo).toISOString()

function request(overrides: Partial<NetworkRequest> = {}): NetworkRequest {
  return {
    id: "r1",
    crew_id: "c1",
    crew_name: "Research",
    host: "api.stripe.com",
    port: 443,
    state: "pending_approval",
    can_approve: false,
    recipients: ["Workspace owners and admins", "Managers with access to manage Research"],
    agent_name: "Scout",
    agent_slug: "scout",
    attempts: 3,
    created_at: iso(12 * 60_000),
    last_requested_at: iso(2 * 60_000),
    ...overrides,
  }
}

function json(body: unknown, status = 200) {
  return { ok: status < 400, status, json: async () => body } as unknown as Response
}

function renderCards(rows: NetworkRequest[]) {
  apiFetch.mockImplementation(async (url: unknown) => (String(url).includes("/network-requests?") ? json(rows) : json({}, 204)))
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <NetworkAccessRequests workspaceId="ws1" chatId="chat1" />
    </QueryClientProvider>,
  )
}

describe("network access request card in a chat", () => {
  beforeEach(() => apiFetch.mockReset())

  it("offers the one approval to someone the server says may approve", async () => {
    renderCards([request({ can_approve: true })])
    const allow = await screen.findByRole("button", { name: "Allow for Research" })
    expect(screen.getByText(/Scout needs/)).toBeTruthy()
    expect(screen.getByText(/Nothing running is interrupted/)).toBeTruthy()
    expect(screen.getByText(/Checked again when you click/)).toBeTruthy()
    fireEvent.click(allow)
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith(
      "/api/v1/crews/c1/network-requests/r1/approve?workspace_id=ws1",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ source: "chat" }) }),
    ))
  })

  it("shows everyone else who decides, and lets them add a reason or remind", async () => {
    renderCards([request()])
    await screen.findByTestId("network-access-recipients")
    expect(screen.queryByRole("button", { name: /Allow for/ })).toBeNull()
    expect(screen.getByTestId("network-access-recipients").textContent).toMatch(/Sent to workspace owners and admins and managers with access to manage Research/)
    expect(screen.getByText(/A message in this chat does not change the network/)).toBeTruthy()

    fireEvent.click(screen.getByRole("button", { name: "Add a reason" }))
    fireEvent.change(screen.getByLabelText("Reason for network access"), { target: { value: "Prices for the weekly report" } })
    fireEvent.click(screen.getByRole("button", { name: "Send reason" }))
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith(
      "/api/v1/chats/chat1/network-requests/r1/feedback?workspace_id=ws1",
      expect.objectContaining({ body: JSON.stringify({ reason: "Prices for the weekly report" }) }),
    ))

    fireEvent.click(await screen.findByRole("button", { name: "Remind them" }))
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith(
      "/api/v1/chats/chat1/network-requests/r1/feedback?workspace_id=ws1",
      expect.objectContaining({ body: JSON.stringify({ remind: true }) }),
    ))
  })

  it("tells the chat the approval is waiting for work to finish", async () => {
    renderCards([request({ state: "pending_idle", approved_at: iso(60_000), approved_by_name: "Pavel Srba" })])
    expect(await screen.findByText("Approved · waiting for work to finish")).toBeTruthy()
    expect(screen.getByText(/Approved by Pavel Srba/)).toBeTruthy()
    expect(screen.queryByRole("button")).toBeNull()
  })

  it("keeps an available site for a day, then lets the chat move on", async () => {
    renderCards([
      request({ id: "new", host: "fresh.example", state: "active", approved_at: iso(60 * 60_000) }),
      request({ id: "old", host: "stale.example", state: "active", approved_at: iso(30 * 60 * 60_000) }),
    ])
    expect(await screen.findByText("fresh.example")).toBeTruthy()
    expect(screen.getByText("fresh.example")).not.toBeVisible()
    screen.getByText("Available sites (1)").click()
    expect(screen.getByText("fresh.example")).toBeVisible()
    expect(screen.queryByText("stale.example")).toBeNull()
  })

  it("shows nothing when the chat has no requests", async () => {
    const { container } = renderCards([])
    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    expect(container.querySelector("[data-testid=network-access-request]")).toBeNull()
  })
})

it("keeps a reason typed further while the first one was being sent", async () => {
  apiFetch.mockReset()
  renderCards([request()])
  const routes = apiFetch.getMockImplementation()!
  let answer!: (r: Response) => void
  apiFetch.mockImplementation((url: unknown, init?: unknown) =>
    String(url).includes("/feedback?") ? new Promise<Response>((resolve) => { answer = resolve }) : routes(url, init))
  fireEvent.click(await screen.findByRole("button", { name: "Add a reason" }))
  fireEvent.change(screen.getByLabelText("Reason for network access"), { target: { value: "Prices" } })
  fireEvent.click(screen.getByRole("button", { name: "Send reason" }))
  await waitFor(() => expect(answer).toBeDefined())
  fireEvent.change(screen.getByLabelText("Reason for network access"), { target: { value: "Prices for the weekly report" } })
  answer(json({}, 204))
  await screen.findByText("Reason added for the approvers.")
  expect(screen.getByLabelText("Reason for network access")).toHaveValue("Prices for the weekly report")
})
