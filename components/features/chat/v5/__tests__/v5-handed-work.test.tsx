import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
const live = vi.hoisted(() => ({ changed: () => {} }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (_event: string, run: () => void) => { live.changed = run } }))

import { V5HandedWork, type HandedWork } from "../states/v5-handed-work"

let work: HandedWork[]
let stopOk: boolean
const posts: string[] = []
const petr: HandedWork = { id: "a1", agent_name: "Petr", status: "RUNNING", stopping: false, can_stop: true }
const quido: HandedWork = { id: "a2", agent_name: "Quido", status: "QUEUED", stopping: false, can_stop: true }
beforeEach(() => {
  work = [petr, quido]; stopOk = true; posts.length = 0
  api.fetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (init?.method === "POST") { posts.push(url); return { ok: stopOk, status: stopOk ? 200 : 500 } }
    return { ok: true, status: 200, json: async () => ({ items: work }) }
  })
})
const show = () => render(<QueryClientProvider client={new QueryClient()}><V5HandedWork chatId="c1" workspaceId="w1" /></QueryClientProvider>)

describe("who goes on after a stop", () => {
  it("names each agent and its state, and stops only the chosen one", async () => {
    show()
    const notice = await screen.findByTestId("v5-handed-work")
    expect(notice).toHaveTextContent("Petr · working")
    expect(notice).toHaveTextContent("Quido · waiting to start")
    work = [{ ...petr, stopping: true }, quido]
    fireEvent.click(within(notice).getByRole("button", { name: "Stop Petr" }))
    await waitFor(() => expect(notice).toHaveTextContent("Petr · stopping"))
    expect(posts).toEqual(["/api/v1/assignments/a1/stop?workspace_id=w1"])
    expect(screen.queryByRole("button", { name: "Stop Petr" })).toBeNull()
    expect(screen.getByRole("button", { name: "Stop Quido" })).toBeEnabled()
  })
  it("goes away when the last one finishes", async () => {
    show()
    await screen.findByTestId("v5-handed-work")
    work = []
    live.changed()
    await waitFor(() => expect(screen.queryByTestId("v5-handed-work")).toBeNull())
  })
  it("offers no Stop to somebody who may not use it", async () => {
    work = [{ ...petr, can_stop: false }]
    show()
    expect(await screen.findByTestId("v5-handed-work")).toHaveTextContent("Petr · working")
    expect(screen.queryByRole("button")).toBeNull()
  })
  it("stops the work of an issue with its issue", async () => {
    work = [{ ...petr, identifier: "QA-7", crew_id: "k1" }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Stop QA-7" }))
    expect(posts).toEqual(["/api/v1/crews/k1/issues/QA-7/stop?workspace_id=w1"])
  })
  it("says when a stop was not taken and lets the person try again", async () => {
    stopOk = false
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Stop Petr" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("The stop was not taken. Try again.")
    expect(screen.getByRole("button", { name: "Stop Petr" })).toBeEnabled()
  })
})
