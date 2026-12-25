import { act, renderHook, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

let params = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => params }))
const workspaces = vi.hoisted(() => [{ id: "a", name: "A" }, { id: "b", name: "B" }])
vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn(async () => new Response(JSON.stringify(workspaces), { status: 200, headers: { "Content-Type": "application/json" } })) }))
import { _resetWorkspaceStoreForTests } from "../use-workspace"
import { usePageWorkspace } from "../use-page-workspace"

const read = () => { params = new URLSearchParams(window.location.search) }
beforeEach(() => { _resetWorkspaceStoreForTests(); localStorage.clear(); window.history.replaceState({ kept: 1, __NA: true, __PRIVATE_NEXTJS_INTERNALS_TREE: {} }, "", "/artifacts?workspace_id=a&q=plan"); read() })
afterEach(() => window.history.replaceState({}, "", "/"))

it("stays in the workspace the person switched to from an address that named another", async () => {
  const view = renderHook(() => usePageWorkspace())
  await waitFor(() => expect(view.result.current).toMatchObject({ workspaceId: "a", loading: false }))
  act(() => view.result.current.setWorkspaceId("b"))
  // The router has not told the page about the new address yet.
  expect(view.result.current).toMatchObject({ workspaceId: "b", loading: true })
  expect(window.location.search).toBe("?workspace_id=b&q=plan")
  // With its own marks on the entry the router would not tell the page at all.
  expect(window.history.state).toEqual({ kept: 1 })
  read(); view.rerender()
  expect(view.result.current).toMatchObject({ workspaceId: "b", loading: false })
})

it("still follows a link that names another workspace", async () => {
  const view = renderHook(() => usePageWorkspace())
  await waitFor(() => expect(view.result.current.workspaceId).toBe("a"))
  window.history.replaceState({}, "", "/artifacts?workspace_id=b"); read(); view.rerender()
  await waitFor(() => expect(view.result.current).toMatchObject({ workspaceId: "b", loading: false }))
})
