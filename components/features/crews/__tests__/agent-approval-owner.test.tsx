import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-fetch")>()),
  apiFetch: (...a: unknown[]) => apiFetch(...a),
}))
vi.mock("@/lib/toast", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

import { toast } from "@/lib/toast"
import { AgentApprovalOwner } from "../agent-approval-owner"

const NOBODY = { agent_id: "a1", creator_known: false, user_id: null, user_name: null, user_email: null, set_by_user_id: null, set_at: null }
const ALEX = { ...NOBODY, user_id: "u-alex", user_name: "Alex" }
const reply = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })

function show(owner: unknown, change: () => Response = () => reply(ALEX)) {
  apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.includes("/members")) return reply([{ id: "m1", role: "ADMIN", created_at: "", user: { id: "u-alex", email: "alex@example.test", full_name: "Alex", avatar_url: null } }])
    return init?.method ? change() : reply(owner)
  })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <AgentApprovalOwner agentId="a1" agentName="Casey" workspaceId="w1" />
    </QueryClientProvider>,
  )
}
const changes = () => apiFetch.mock.calls.filter(([, init]) => init?.method).map(([url, init]) => [init.method, url, init.body])

describe("the person responsible for an agent's approvals", () => {
  beforeEach(() => vi.clearAllMocks())
  afterEach(cleanup)

  it("sets a member and shows them", async () => {
    show(NOBODY)
    const select = await screen.findByLabelText("Person responsible for approvals")
    await screen.findByRole("option", { name: "Alex" })
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled()
    fireEvent.change(select, { target: { value: "u-alex" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    expect(changes()).toEqual([["PUT", "/api/v1/agents/a1/approval-owner?workspace_id=w1", '{"user_id":"u-alex"}']])
    expect(select).toHaveValue("u-alex")
  })

  it("removes the person", async () => {
    show(ALEX, () => reply(NOBODY))
    const select = await screen.findByLabelText("Person responsible for approvals")
    await waitFor(() => expect(select).toBeEnabled())
    expect(select).toHaveValue("u-alex")
    fireEvent.change(select, { target: { value: "" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(changes()).toHaveLength(1))
    expect(changes()[0][0]).toBe("DELETE")
  })

  it("says the server's reason when it refuses", async () => {
    show(NOBODY, () => reply({ error: "This person is not a member of the workspace." }, 400))
    await screen.findByRole("option", { name: "Alex" })
    fireEvent.change(screen.getByLabelText("Person responsible for approvals"), { target: { value: "u-alex" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("not a member")))
  })

  it("shows nothing for an agent with a recorded creator", async () => {
    show({ ...NOBODY, creator_known: true })
    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    await new Promise((r) => setTimeout(r, 0))
    expect(screen.queryByTestId("agent-approval-owner")).not.toBeInTheDocument()
    expect(apiFetch).toHaveBeenCalledTimes(1)
  })
})
