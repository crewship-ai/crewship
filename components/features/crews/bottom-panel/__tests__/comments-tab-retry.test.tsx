import { expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

const fetcher = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetcher }))
import { CommentsTab } from "../comments-tab"

it.each([
  ["was lost", () => { throw new TypeError("Failed to fetch") }],
  ["was cut off", () => new Response('{"id":"c1","bo', { status: 201 })],
  ["was empty", () => Response.json({}, { status: 201 })],
])("keeps a comment whose answer %s and sends it again as the same one", async (_what, first) => {
  Element.prototype.scrollIntoView = vi.fn()
  const keys: string[] = []
  fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
    if (init?.method !== "POST") return Response.json([])
    keys.push(new Headers(init.headers).get("Idempotency-Key") ?? "")
    if (keys.length === 1) return first()
    return Response.json({ id: `c${keys.length}`, mission_id: "m", author_type: "user", author_id: "u", body: "Paid.", created_at: "2026-12-26T00:00:00Z", updated_at: "2026-12-26T00:00:00Z" })
  })
  render(<CommentsTab workspaceId="ws" context={{ kind: "mission", missionId: "m", identifier: "ENG-1", crewId: "crew", crewSlug: "eng" }} />)
  const box = await screen.findByLabelText("Write a comment")
  fireEvent.change(box, { target: { value: "Paid." } })
  for (let n = 1; n <= 2; n++) {
    await waitFor(() => expect(screen.getByRole("button", { name: "Send" })).toBeEnabled())
    fireEvent.click(screen.getByRole("button", { name: "Send" }))
    await waitFor(() => expect(keys).toHaveLength(n))
  }
  await waitFor(() => expect(box).toHaveValue(""))
  expect(keys[0]).not.toBe("")
  expect(keys[1]).toBe(keys[0])
})

it("keeps the next comment typed while the first was being sent", async () => {
  Element.prototype.scrollIntoView = vi.fn()
  let answer!: (r: Response) => void
  fetcher.mockImplementation(async (_url: string, init?: RequestInit) =>
    init?.method === "POST" ? new Promise<Response>((resolve) => { answer = resolve }) : Response.json([]))
  render(<CommentsTab workspaceId="ws" context={{ kind: "mission", missionId: "m", identifier: "ENG-1", crewId: "crew", crewSlug: "eng" }} />)
  const box = await screen.findByLabelText("Write a comment")
  fireEvent.change(box, { target: { value: "Paid." } })
  fireEvent.click(screen.getByRole("button", { name: "Send" }))
  await waitFor(() => expect(answer).toBeDefined())
  fireEvent.change(box, { target: { value: "And filed." } })
  answer(Response.json({ id: "c1", mission_id: "m", author_type: "user", author_id: "u", body: "Paid.", created_at: "2026-12-26T00:00:00Z", updated_at: "2026-12-26T00:00:00Z" }))
  await screen.findByText("Paid.")
  expect(box).toHaveValue("And filed.")
})
