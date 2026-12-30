import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const h = vi.hoisted(() => ({ fetch: vi.fn(), error: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetch }))
vi.mock("@/lib/toast", () => ({ toast: { error: h.error } }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import { AddMemberDialog } from "../add-member-dialog"
import { CrewMembers } from "../crew-members"

const user = (id: string) => ({ user: { id, email: `${id}@example.invalid`, full_name: null } })
const open = (canEdit: boolean) => {
  render(<CrewMembers members={[]} crewId="crew" workspaceId="ws" canEdit={canEdit} canManage onMembersChange={vi.fn()} />)
  fireEvent.click(screen.getByRole("button", { name: "Add Member" }))
}
beforeEach(() => h.fetch.mockReset())
afterEach(cleanup)

const note = /You cannot add yourself. Ask a workspace owner, an admin or another manager/

it("leaves a manager out of the choice and says who can add them", async () => {
  h.fetch.mockResolvedValue({ ok: true, json: async () => [user("me")] })
  open(false)
  expect(await screen.findByText(note)).toBeInTheDocument()
  expect(screen.getByText("Everyone else in the workspace is already in this crew.")).toBeInTheDocument()
})

it("still offers a manager the other people", async () => {
  h.fetch.mockResolvedValue({ ok: true, json: async () => [user("me"), user("other")] })
  open(false)
  expect(await screen.findByRole("combobox", { name: "Select workspace member" })).toBeInTheDocument()
  expect(screen.getByText(note)).toBeInTheDocument()
})

it("lets an owner or admin choose themselves", async () => {
  h.fetch.mockResolvedValue({ ok: true, json: async () => [user("me")] })
  open(true)
  await waitFor(() => expect(screen.getByRole("combobox", { name: "Select workspace member" })).toBeInTheDocument())
  expect(screen.queryByText(note)).toBeNull()
})

it("reads crew membership after a lost response without submitting again", async () => {
  const user = { id: "u", full_name: "Ann", email: "ann@example.org" }
  const members = [{ user_id: "u", user }]
  h.fetch.mockResolvedValueOnce(Response.json([{ user }]))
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
  expect(h.fetch.mock.calls.map(([, init]) => init?.method ?? "GET")).toEqual(["GET", "POST", "GET"])
})
