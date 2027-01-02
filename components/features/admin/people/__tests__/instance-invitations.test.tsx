import { beforeEach, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

import { InstanceInvitations } from "../instance-invitations"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => h.apiFetch(...a) }))

const inv = {
  id: "i1", workspace_id: "w1", workspace_name: "Sales", email: "new@example.com", role: "MEMBER", role_meaning: "Member",
  invited_by: "owner@example.com", expires_at: "2099-01-01T00:00:00Z", approved: false, account: "none",
}
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })

beforeEach(() => h.apiFetch.mockReset())

it("approves exactly the invitation that was shown and hands over the setup link", async () => {
  h.apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => init?.method === "POST"
    ? json({ id: "i1", user_id: "u1", email: "new@example.com", setup_url: "https://crewship.example.com/reset-password?token=t", expires_at: "2099-01-01T00:00:00Z" })
    : json([inv]))
  const onLink = vi.fn()
  render(<InstanceInvitations onLink={onLink} onApproved={vi.fn()} />)
  fireEvent.click(await screen.findByRole("button", { name: "Approve new@example.com" }))
  expect(h.apiFetch.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "I checked, approve" }))
  await waitFor(() => expect(onLink).toHaveBeenCalledWith(expect.objectContaining({ email: "new@example.com", userId: "u1" })))
  const [url, init] = h.apiFetch.mock.calls.find(([, i]) => i?.method === "POST")!
  expect(url).toBe("/api/v1/admin/instance/invitations/i1/approve")
  expect(JSON.parse(init.body)).toEqual({ workspace_id: "w1", email: "new@example.com", role: "MEMBER" })
})

it("shows nothing when nothing is open and says when the list could not be read", async () => {
  h.apiFetch.mockResolvedValue(json([]))
  const { container, unmount } = render(<InstanceInvitations onLink={vi.fn()} onApproved={vi.fn()} />)
  await waitFor(() => expect(h.apiFetch).toHaveBeenCalled())
  expect(container).toBeEmptyDOMElement()
  unmount()
  h.apiFetch.mockResolvedValue(json({}, 500))
  render(<InstanceInvitations onLink={vi.fn()} onApproved={vi.fn()} />)
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be read")
})
