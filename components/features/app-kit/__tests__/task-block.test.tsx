import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ data: {} as object, fetch: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => state.data }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-proposals", () => ({ useArtifactProposals: () => null }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: state.fetch }))

import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"
import type { AppKitAccess } from "../context"

type Rows = Record<string, Record<string, unknown>>
const collection = (name: string, rows: Rows) => ({ collection: name, code_version: 3, documents: Object.entries(rows).map(([id, value]) => ({ id, version: 1, value, updated_at: "2026-12-01T00:00:00Z", source_label: "Agent", source_kind: "agent" })) })
const data = (done: Rows) => { state.data = { pending: false, collections: [collection("tasks", { a: { name: "Plant the hedge", due: "2026-12-24", note: "Two rows" }, b: { name: "Lay the path" } }), collection("ticks", done)] } }
const BLOCK = { id: "todo", type: "tasks", title: "To do", source: { collection: "tasks" }, fields: { title: "name", note: "note", due: "due" }, done: "ticks" }

function open(access?: AppKitAccess) {
  const client = new QueryClient()
  const files = [
    { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", screens: [{ id: "s", title: "S", blocks: [BLOCK] }] }) },
    { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["tasks","ticks"]}` },
  ]
  const tree = () => <QueryClientProvider client={client}><AppKitView check={checkApp(files)} pageId="p1" files={files} screen="" onScreen={() => {}} access={access} source={{ workspaceId: "w", slug: "@p1", version: 3, files: [] }} /></QueryClientProvider>
  return { ...render(tree()), tree }
}
const box = (name: string) => screen.getByRole("checkbox", { name })

beforeEach(() => data({ b: { done: true }, gone: { done: true } }))
afterEach(() => { cleanup(); state.fetch.mockReset() })

it("reads the state from the other collection, and only true is done", () => {
  data({ a: { done: "true" }, b: { done: true }, gone: { done: true } })
  open({ forms: "open", remove: true })
  expect(box("Plant the hedge")).not.toBeChecked()
  expect(box("Plant the hedge")).toHaveAccessibleDescription(/Due .*24.* · Two rows/)
  expect(box("Lay the path")).toBeChecked()
  expect(screen.getByText("1 of 2 done")).toBeInTheDocument()
})

it("ticks a task at once and keeps it when the data says the same", async () => {
  state.fetch.mockResolvedValueOnce(new Response(`{"done":true,"changed":true}`, { status: 200 }))
  const { rerender, tree } = open({ forms: "open", remove: true })
  fireEvent.click(box("Plant the hedge"))
  expect(box("Plant the hedge")).toBeChecked()
  expect(screen.getByText("2 of 2 done")).toBeInTheDocument()
  // A second click before the answer sends nothing.
  fireEvent.click(box("Plant the hedge"))
  expect(state.fetch).toHaveBeenCalledTimes(1)
  expect(state.fetch.mock.calls[0][0]).toBe("/api/v1/pages/%40p1/artifact/tasks/todo/a?workspace_id=w")
  expect(state.fetch.mock.calls[0][1].method).toBe("PUT")
  expect(JSON.parse(state.fetch.mock.calls[0][1].body)).toEqual({ version: 3, done: true })
  data({ a: { done: true }, b: { done: true } })
  rerender(tree())
  await waitFor(() => expect(box("Plant the hedge")).not.toHaveAttribute("aria-busy"))
  expect(box("Plant the hedge")).toBeChecked()
})

it("puts the tick back and says why when it was not saved", async () => {
  state.fetch.mockResolvedValueOnce(new Response(`{"code":"task_changed"}`, { status: 409 }))
  open({ forms: "open", remove: true })
  fireEvent.click(box("Lay the path"))
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Lay the path: The App has changed since you opened it."))
  await waitFor(() => expect(box("Lay the path")).toBeChecked())
})

it("only shows the state to a reader and on an earlier version", () => {
  const { unmount } = open()
  expect(box("Lay the path")).toBeChecked()
  expect(box("Lay the path")).toBeDisabled()
  unmount()
  open({ forms: "old", remove: false })
  expect(box("Lay the path")).toBeDisabled()
  expect(screen.getByText(/Open the current one to tick off tasks/)).toBeInTheDocument()
})
