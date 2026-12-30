import { beforeEach, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

import { AccountReviews } from "../account-reviews"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => h.apiFetch(...a) }))

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const base = { full_name: "", evidence: "workspace_link", instance_administrator: false, workspaces: ["Sales"], otherwise_suspended: false, suspended_reason: "" }
const suspended = { ...base, user_id: "u1", email: "out@example.com", result: "suspended" }
const listed = { ...base, user_id: "u2", email: "in@example.com", result: "listed" }

function posted() {
  const [url, init] = h.apiFetch.mock.calls.find(([, i]) => i?.method === "POST")!
  return { url, body: JSON.parse(init.body) }
}

beforeEach(() => h.apiFetch.mockReset())

it("renews a suspended account only after the question, and hands over the link", async () => {
  h.apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => init?.method === "POST"
    ? json({ user_id: "u1", email: "out@example.com", setup_url: "https://crewship.example.com/reset-password?token=t", expires_at: "2099-01-01T00:00:00Z" })
    : json([suspended]))
  const onLink = vi.fn()
  render(<AccountReviews onLink={onLink} onSettled={vi.fn()} />)
  fireEvent.click(await screen.findByRole("button", { name: "Renew access of out@example.com" }))
  expect(screen.queryByRole("button", { name: "Keep access of out@example.com" })).toBeNull()
  expect(h.apiFetch.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "I checked, renew" }))
  await waitFor(() => expect(onLink).toHaveBeenCalledWith(expect.objectContaining({ email: "out@example.com", userId: "u1" })))
  expect(posted()).toEqual({ url: "/api/v1/admin/instance/account-reviews/u1", body: { email: "out@example.com", decision: "renew" } })
})

it("says that an account an administrator suspended stays suspended", async () => {
  h.apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => init?.method === "POST"
    ? json({ user_id: "u1", email: "out@example.com", setup_url: "", expires_at: "", suspended: true })
    : json([{ ...suspended, otherwise_suspended: true, suspended_reason: "left the company" }]))
  const onLink = vi.fn(), onSettled = vi.fn()
  render(<AccountReviews onLink={onLink} onSettled={onSettled} />)
  expect(await screen.findByText(/suspended by an administrator: left the company/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: "Renew access of out@example.com" }))
  expect(await screen.findByText(/it stays suspended/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: "I checked, renew" }))
  await waitFor(() => expect(onSettled).toHaveBeenCalled())
  expect(onLink).not.toHaveBeenCalled()
})

it("takes a listed account off the list without a link", async () => {
  h.apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => init?.method === "POST"
    ? json({ user_id: "u2", email: "in@example.com", setup_url: "", expires_at: "" }) : json([listed]))
  const onLink = vi.fn(), onSettled = vi.fn()
  render(<AccountReviews onLink={onLink} onSettled={onSettled} />)
  fireEvent.click(await screen.findByRole("button", { name: "Keep access of in@example.com" }))
  fireEvent.click(await screen.findByRole("button", { name: "I checked, keep" }))
  await waitFor(() => expect(onSettled).toHaveBeenCalled())
  expect(posted().body).toEqual({ email: "in@example.com", decision: "keep" })
  expect(onLink).not.toHaveBeenCalled()
})

it("shows nothing when nobody waits and says when the list could not be read", async () => {
  h.apiFetch.mockResolvedValue(json([]))
  const { container, unmount } = render(<AccountReviews onLink={vi.fn()} onSettled={vi.fn()} />)
  await waitFor(() => expect(h.apiFetch).toHaveBeenCalled())
  expect(container).toBeEmptyDOMElement()
  unmount()
  h.apiFetch.mockResolvedValue(json({}, 500))
  render(<AccountReviews onLink={vi.fn()} onSettled={vi.fn()} />)
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be read")
})
