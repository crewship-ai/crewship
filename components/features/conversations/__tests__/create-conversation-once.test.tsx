import { beforeEach, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"

const fetcher = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: fetcher }))
import { CreateConversation } from "../workspace-conversations"

const keys = () => fetcher.mock.calls.filter(([, init]) => init?.method === "POST").map(([, init]) => JSON.parse(init.body).client_id)
const create = async () => {
  await waitFor(() => expect(screen.getByRole("button", { name: "Create conversation" })).toBeEnabled())
  fireEvent.click(screen.getByRole("button", { name: "Create conversation" }))
}

beforeEach(() => fetcher.mockReset())

it("asks for the same conversation after a lost answer, and for another one once it was changed", async () => {
  fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
    if (init?.method === "POST") throw new TypeError("Failed to fetch")
    return Response.json([])
  })
  render(<QueryClientProvider client={new QueryClient()}><CreateConversation workspaceId="ws" userId="alice" initialKind="channel" onCreated={vi.fn()} /></QueryClientProvider>)
  const name = screen.getByPlaceholderText("Design team")
  fireEvent.change(name, { target: { value: "Launch" } })
  for (let n = 1; n <= 2; n++) {
    await create()
    await waitFor(() => expect(keys()).toHaveLength(n))
  }
  fireEvent.change(name, { target: { value: "Launch 2" } })
  await create()
  await waitFor(() => expect(keys()).toHaveLength(3))
  expect(keys()[0]).toEqual(expect.any(String))
  expect(keys()[1]).toBe(keys()[0])
  expect(keys()[2]).not.toBe(keys()[0])
})
