import { cleanup, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))

import { WhilePrivate } from "../sharing/private-artifact"

afterEach(() => { cleanup(); request.mockReset() })

// The history of Slides and the panel beside a chat replace this component in
// their own tests, so what it does with the server's answer is checked here.
it.each([
  ["private", { private_audience: true }, 200, true],
  ["not private", { private_audience: false }, 200, false],
  ["an answer that does not say", { slug: "launch" }, 200, false],
  ["a refusal", { private_audience: true }, 403, false],
])("shows Share for the shared version only while the page is private: %s", async (_name, body, status, shown) => {
  request.mockImplementation(async () => Response.json(body, { status }))
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><WhilePrivate workspaceId="w" slug="@p1"><button>Share</button></WhilePrivate></QueryClientProvider>)
  expect(screen.queryByRole("button")).toBeNull()
  await waitFor(() => expect(client.isFetching()).toBe(0))
  expect(request.mock.calls.map(call => call[0])).toEqual(["/api/v1/pages/%40p1?workspace_id=w"])
  await waitFor(() => expect(screen.queryAllByRole("button")).toHaveLength(shown ? 1 : 0))
})
