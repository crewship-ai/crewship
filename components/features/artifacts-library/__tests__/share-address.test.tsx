import { setPublicOrigin } from "@/lib/public-address"
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))

import { ShareAddress } from "../sharing/share-address"

const NONE = { name: "", url: "", earlier: [] }
const SALES = { name: "sales", url: "/artifacts/sales", earlier: ["revenue"] }
let write: (method: string, body: { name: string; reassign: boolean } | null) => Response
const serve = (address: unknown, status = 200) => request.mockImplementation(async (_: string, init?: RequestInit) =>
  init?.method ? write(init.method, init.body ? JSON.parse(String(init.body)) : null) : Response.json(address, { status }))
const mount = () => render(<QueryClientProvider client={new QueryClient()}><ShareAddress workspaceId="w" slug="@p1" /></QueryClientProvider>)
const field = () => screen.findByRole("textbox", { name: /Short address/ })
const writes = () => request.mock.calls.filter(([, init]) => init?.method).map(([, init]) => [init.method, init.body ? JSON.parse(init.body) : null])

beforeEach(() => { request.mockReset(); write = () => { throw new Error("unexpected write") } })
afterEach(cleanup)

it("is not shown to someone who may not change it", async () => {
  serve({ error: "no" }, 403)
  const { container } = mount()
  await waitFor(() => expect(request).toHaveBeenCalled())
  await new Promise(resolve => setTimeout(resolve, 0))
  expect(container).toBeEmptyDOMElement()
})

it("saves a name in small letters and offers the free one when it is taken", async () => {
  serve(NONE)
  write = (_, body) => body?.name === "sales"
    ? Response.json({ error: "This address is not free. sales-2 is.", code: "artifact_address_taken", suggestion: "sales-2" }, { status: 409 })
    : Response.json({ name: "sales-2", url: "/artifacts/sales-2", earlier: [] })
  mount()
  fireEvent.change(await field(), { target: { value: "Sales" } })
  fireEvent.click(screen.getByRole("button", { name: "Save address" }))
  fireEvent.click(await screen.findByRole("button", { name: "Use sales-2" }))
  expect(await screen.findByRole("button", { name: "Copy link" })).toBeInTheDocument()
  expect(writes()).toEqual([["PUT", { name: "sales", reassign: false }], ["PUT", { name: "sales-2", reassign: false }]])
})

it("takes another artifact's old name only after a decision", async () => {
  serve(NONE)
  write = (_, body) => body?.reassign
    ? Response.json({ name: "sales", url: "/artifacts/sales", earlier: [] })
    : Response.json({ error: "Another artifact of this workspace had this address.", code: "artifact_address_reassign" }, { status: 409 })
  mount()
  fireEvent.change(await field(), { target: { value: "sales" } })
  fireEvent.click(screen.getByRole("button", { name: "Save address" }))
  fireEvent.click(await screen.findByRole("button", { name: "Use it here" }))
  await waitFor(() => expect(writes()).toEqual([["PUT", { name: "sales", reassign: false }], ["PUT", { name: "sales", reassign: true }]]))
})

it("can remove earlier addresses when there is no current one", async () => {
  serve({ name: "", url: "", earlier: ["revenue"] })
  mount()
  fireEvent.click(await screen.findByRole("button", { name: "Remove" }))
  expect(screen.getByText(/Links with the earlier addresses will stop working/)).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Copy link" })).toBeNull()
})

it("says what stops working before it removes the address", async () => {
  serve(SALES)
  write = () => Response.json(NONE)
  mount()
  expect(await screen.findByText(/Earlier addresses still work: revenue/)).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Remove" }))
  expect(screen.getByText(/and the earlier ones will stop working/)).toBeInTheDocument()
  expect(writes()).toEqual([])
  fireEvent.click(screen.getByRole("button", { name: "Remove address" }))
  await waitFor(() => expect(writes()).toEqual([["DELETE", null]]))
})

it("checks the short address after an uncertain change", async () => {
  serve(NONE)
  write = () => Response.json({}, { status: 502 })
  mount()
  fireEvent.change(await field(), { target: { value: "sales" } })
  fireEvent.click(screen.getByRole("button", { name: "Save address" }))
  expect(await screen.findByRole("alert")).toHaveTextContent(/couldn’t confirm/i)
  expect(request).toHaveBeenCalledTimes(3)
  expect(writes()).toHaveLength(1)
})

it("copies the whole address, with the server's public one first", async () => {
  const writeText = vi.fn(async () => {})
  vi.stubGlobal("isSecureContext", true)
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true })
  setPublicOrigin("https://crew.example.com")
  try {
    serve(SALES)
    mount()
    fireEvent.click(await screen.findByRole("button", { name: "Copy link" }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("https://crew.example.com/artifacts/sales"))
  } finally { setPublicOrigin(""); vi.unstubAllGlobals() }
})
