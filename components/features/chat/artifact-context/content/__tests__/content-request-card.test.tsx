import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))

import { ContentRequestCard, contentRequestOfTool } from "../content-request-card"

const PENDING = {
  id: "acr_1", state: "pending", agent_name: "Flora", title: "Let Flora add content to a page?", text: "Flora can add entries to the page you choose.",
  blocked: "", pages: [{ id: "p1", name: "Novak garden", collections: [{ collection: "diary", label: "What we did" }] }, { id: "p2", name: "Lake park", collections: [{ collection: "diary", label: "Work diary" }, { collection: "log", label: "Watering" }] }],
  page: null, active: false, continues: false,
}
const ALLOWED = { ...PENDING, state: "allowed", pages: [], page: { id: "p2", name: "Lake park" }, active: true, continues: true }
const mount = () => render(<ContentRequestCard requestId="acr_1" workspaceId="w" agentId="a" chatId="c" />)
const answers = () => request.mock.calls.filter(([, init]) => init?.method === "POST").map(([, init]) => JSON.parse(init.body))
const serve = (first: unknown, status = 200, post: () => Response = () => { throw new Error("unexpected answer") }) =>
  request.mockImplementation(async (_: string, init?: RequestInit) => init?.method === "POST" ? post() : Response.json(first, { status }))
const step = (name: string) => ({ id: "t", type: "tool_call", content: name }) as unknown as TurnPart
const result = (content: string) => ({ id: "r", type: "tool_result", content }) as unknown as TurnPart

beforeEach(() => { request.mockReset() })
afterEach(cleanup)

it("takes only the ID from the agent's step", () => {
  const body = JSON.stringify({ status: "asked", request_id: "acr_1", end_turn: true })
  expect(contentRequestOfTool(step("mcp__crewship-routines__artifact_content_request"), result(JSON.stringify([{ type: "text", text: body }])))).toBe("acr_1")
  expect(contentRequestOfTool(step("artifact_content_request"), result(body))).toBe("acr_1")
  expect(contentRequestOfTool(step("artifact_content_request"), result(JSON.stringify({ status: "nothing_to_ask" })))).toBeUndefined()
  expect(contentRequestOfTool(step("artifact_content_request"), result(JSON.stringify({ request_id: "../approvals/1" })))).toBeUndefined()
  expect(contentRequestOfTool(step("Bash"), result(body))).toBeUndefined()
  expect(contentRequestOfTool(step("artifact_content_request"))).toBeUndefined()
})

it("allows only after a page was chosen", async () => {
  serve(PENDING, 200, () => Response.json(ALLOWED))
  mount()
  const allow = await screen.findByRole("button", { name: "Allow" })
  expect(allow).toBeDisabled()
  fireEvent.change(screen.getByRole("combobox", { name: "Page" }), { target: { value: "p2" } })
  expect(screen.getByText("Adds to: Work diary, Watering")).toBeInTheDocument()
  fireEvent.click(allow)
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Allowed: Lake park. It stays until you remove it in Share."))
  expect(answers()).toEqual([{ decision: "allow", page_id: "p2", collections: ["diary", "log"] }])
  expect(screen.queryByRole("button")).toBeNull()
})

it("names the only page and can decline", async () => {
  serve({ ...PENDING, pages: PENDING.pages.slice(0, 1) }, 200, () => Response.json({ ...PENDING, state: "declined", pages: [] }))
  mount()
  expect(await screen.findByText("Novak garden")).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Allow" })).toBeEnabled()
  fireEvent.click(screen.getByRole("button", { name: "Not now" }))
  expect(await screen.findByText("Not now. Nothing was changed.")).toBeInTheDocument()
  expect(answers()).toEqual([{ decision: "decline" }])
})

it("says why it cannot be allowed", async () => {
  serve({ ...PENDING, blocked: "Your workspace doesn't allow this agent's crew to change pages. Ask an admin." })
  mount()
  expect(await screen.findByText(/Ask an admin/)).toBeInTheDocument()
  expect(screen.queryByRole("button")).toBeNull()
})

it("shows nothing to anyone else and offers another try after a failure", async () => {
  serve({ error: "Not found" }, 404)
  const { container, unmount } = mount()
  await waitFor(() => expect(request).toHaveBeenCalled())
  await new Promise(resolve => setTimeout(resolve, 0))
  expect(container).toBeEmptyDOMElement()
  unmount()
  serve({ error: "down" }, 500)
  mount()
  expect(await screen.findByRole("button", { name: "Try again" })).toBeInTheDocument()
})

it("shows the answer given in another window", async () => {
  let reads = 0
  request.mockImplementation(async (_: string, init?: RequestInit) => init?.method === "POST"
    ? Response.json({ error: "This was already answered.", code: "content_request_answered" }, { status: 409 })
    : Response.json(reads++ === 0 ? { ...PENDING, pages: PENDING.pages.slice(0, 1) } : ALLOWED))
  mount()
  fireEvent.click(await screen.findByRole("button", { name: "Not now" }))
  const outcome = await screen.findByText(/Allowed: Lake park/)
  // The focus follows in an effect after the text is shown.
  await waitFor(() => expect(outcome).toHaveFocus())
  expect(screen.getByRole("alert")).toHaveTextContent("already answered")
})

it("keeps one status region and moves the keyboard to it with the answer", async () => {
  let finish = (_: Response) => {}
  request.mockImplementation((_: string, init?: RequestInit) => init?.method === "POST"
    ? new Promise<Response>(resolve => { finish = resolve })
    : Promise.resolve(Response.json({ ...PENDING, pages: PENDING.pages.slice(1) })))
  mount()
  const allow = await screen.findByRole("button", { name: "Allow" })
  const status = screen.getByRole("status")
  expect(status).toBeEmptyDOMElement()
  allow.focus()
  fireEvent.click(allow)
  // Still there while it saves, and a second click sends nothing.
  await waitFor(() => expect(allow).toHaveAttribute("aria-disabled", "true"))
  expect(allow).toHaveFocus()
  fireEvent.click(allow)
  finish(Response.json(ALLOWED))
  await waitFor(() => expect(status).toHaveFocus())
  expect(screen.getByRole("status")).toBe(status)
  expect(status).toHaveTextContent("Allowed: Lake park.")
  expect(answers()).toHaveLength(1)
})

it.each([
  ["the agent goes on", ALLOWED, "Allowed: Lake park. It stays until you remove it in Share."],
  ["the agent could not go on", { ...ALLOWED, continues: false }, "Allowed: Lake park. It stays until you remove it in Share. Ask the agent again to continue."],
  ["the permission was removed", { ...ALLOWED, active: false, continues: false }, "You allowed this: Lake park. The permission has ended."],
])("tells after a reload that %s, without taking the focus", async (_, view, said) => {
  serve(view)
  mount()
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent(said))
  expect(screen.getByRole("status").textContent).toBe(said)
  expect(screen.getByRole("status")).not.toHaveFocus()
})

it("keeps the keyboard on the button when the answer was not saved", async () => {
  serve({ ...PENDING, pages: PENDING.pages.slice(0, 1) }, 200, () => Response.json({ error: "down" }, { status: 500 }))
  mount()
  const allow = await screen.findByRole("button", { name: "Allow" })
  allow.focus()
  fireEvent.click(allow)
  expect(await screen.findByRole("alert")).toHaveTextContent("Your answer was not saved. Try again.")
  expect(allow).toHaveFocus()
})
