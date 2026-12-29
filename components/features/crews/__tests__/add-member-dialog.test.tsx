import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { AddMemberDialog } from "../add-member-dialog"

const h = vi.hoisted(() => ({ request: vi.fn(), error: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.request }))
vi.mock("@/lib/toast", () => ({ toast: { error: h.error } }))

it("reads crew membership after a lost response without submitting again", async () => {
  const user = { id: "u", full_name: "Ann", email: "ann@example.org" }
  const members = [{ user_id: "u", user }]
  h.request.mockResolvedValueOnce(Response.json([{ user }]))
    .mockResolvedValueOnce(new Response(null, { status: 502 }))
    .mockResolvedValueOnce(Response.json(members))
  const read = vi.fn()
  render(<AddMemberDialog open workspaceId="w" crewId="c" existingMemberIds={[]} onMemberAdded={vi.fn()}
    onMembersRead={read} onOpenChange={vi.fn()} />)
  const trigger = await screen.findByLabelText("Select workspace member")
  await waitFor(() => expect(trigger).toBeEnabled())
  fireEvent.keyDown(trigger, { key: "Enter" })
  fireEvent.click(await screen.findByRole("option", { name: /Ann/ }))
  fireEvent.click(screen.getByRole("button", { name: "Add Member" }))
  await waitFor(() => expect(read).toHaveBeenCalledWith(members))
  expect(h.error).toHaveBeenCalledWith(expect.stringMatching(/couldn’t confirm/i))
  expect(h.request.mock.calls.map(([, init]) => init?.method ?? "GET")).toEqual(["GET", "POST", "GET"])
})
