vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "guest" } } }) }))
vi.mock("../restricted-routine-definitions", () => ({ RestrictedRoutineDefinitions: () => null }))
import React from "react"
import { afterEach, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { RestrictedRoutines } from "../restricted-routines"
import RoutinesPage from "@/app/(dashboard)/routines/page"

const api = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api }))
const workspace = vi.hoisted(() => ({ mode: "restricted" }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "workspace", workspace: { currentUserAccessMode: workspace.mode }, workspaces: [{ id: "workspace", currentUserAccessMode: workspace.mode }], loading: false }) }))
vi.mock("../routines-layout", () => ({ RoutinesLayout: () => <div>Trusted routine editor</div> }))
afterEach(() => { cleanup(); sessionStorage.clear(); api.mockReset(); vi.restoreAllMocks(); workspace.mode = "restricted" })
const catalog = [{ slug: "allowed", name: "Allowed routine", definition_hash: "frozen-hash", execution_hash: "compiled-graph-hash", inputs: [{ name: "task", type: "string", required: true }] }]
function response(body: unknown, status = 200) { return new Response(JSON.stringify(body), { status }) }

it("invokes only the admitted routine and polls its private receipt", async () => {
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-routines")) return response(catalog)
    if (init?.method === "POST") return response({ run_id: "private-run", status: "SCHEDULED" }, 202)
    if (url.endsWith("/restricted-routine-runs/private-run")) return response({ run_id: "private-run", status: "completed", step_outputs: { answer: "OWN_RESULT_CANARY" } })
    throw new Error(`Unexpected shared request ${url}`)
  })
  render(<RestrictedRoutines workspaceId="workspace" />)
  await screen.findByRole("radio", { name: /Allowed routine/ })
  fireEvent.click(screen.getByRole("radio", { name: /Allowed routine/ }))
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
  await screen.findByText("OWN_RESULT_CANARY")
  const submit = api.mock.calls.find(([, init]) => init?.method === "POST")!
  expect(submit[0]).toBe("/api/v1/workspaces/workspace/pipelines/allowed/run")
  expect(JSON.parse(submit[1].body)).toEqual({ inputs: { task: "private input" }, expected_definition_hash: "frozen-hash", expected_execution_hash: "compiled-graph-hash" })
  expect(submit[1].headers["Idempotency-Key"]).toBeTruthy()
  expect(api.mock.calls.some(([url]) => url.includes("/journal") || url.endsWith("/pipelines") || url.includes("/agents"))).toBe(false)
})

it("retries an unknown submission with the same frozen request and hides revoked output", async () => {
  let submitted = 0
  let polls = 0
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-routines")) return response(catalog)
    if (init?.method === "POST") { if (++submitted === 1) throw new TypeError("network disconnected"); return response({ run_id: "private-run", status: "DEDUPED" }, 202) }
    if (url.endsWith("/restricted-routine-runs/private-run")) { if (++polls === 1) return response({ run_id: "private-run", status: "running", step_outputs: { answer: "REVOKED_RESULT_CANARY" } }); return response({ error: "unavailable" }, 404) }
    throw new Error("Unexpected shared request")
  })
  render(<RestrictedRoutines workspaceId="workspace" />)
  await screen.findByRole("radio", { name: /Allowed routine/ })
  fireEvent.click(screen.getByRole("radio", { name: /Allowed routine/ }))
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
  await screen.findByText(/Could not confirm the outcome/)
  fireEvent.click(screen.getByRole("button", { name: "Retry request" }))
  await screen.findByText("REVOKED_RESULT_CANARY")
  await screen.findByText("This run is no longer available.", {}, { timeout: 3000 })
  await waitFor(() => expect(screen.queryByText("REVOKED_RESULT_CANARY")).toBeNull())
  const submits = api.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(submits[0][1].body).toBe(submits[1][1].body)
  expect(submits[0][1].headers["Idempotency-Key"]).toBe(submits[1][1].headers["Idempotency-Key"])
})

it("ordinary routines page automatically selects the server membership profile", async () => {
  api.mockResolvedValue(response(catalog))
  const mounted = render(<RoutinesPage />)
  await screen.findByRole("radio", { name: /Allowed routine/ })
  expect(screen.queryByText("Trusted routine editor")).toBeNull()
  expect(api).toHaveBeenCalledWith("/api/v1/workspaces/workspace/restricted-routines", expect.anything())
  mounted.unmount()
  workspace.mode = "trusted"
  render(<RoutinesPage />)
  expect(screen.getByText("Trusted routine editor")).toBeTruthy()
})

it("shows interrupted work as needing review without another model wake", async () => {
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-routines")) return response(catalog)
    if (init?.method === "POST") return response({ run_id: "private-run", status: "SCHEDULED" }, 202)
    if (url.endsWith("/restricted-routine-runs/private-run")) return response({ run_id: "private-run", status: "needs_reconciliation", step_outputs: {} })
    throw new Error(`Unexpected shared request ${url}`)
  })
  render(<RestrictedRoutines workspaceId="workspace" />)
  await screen.findByRole("radio", { name: /Allowed routine/ })
  fireEvent.click(screen.getByRole("radio", { name: /Allowed routine/ }))
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
  expect(await screen.findByText("Needs review")).toHaveAttribute("data-slot", "status-pill")
  expect(screen.getByText(/It will not run again automatically/)).toBeInTheDocument()
  expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
})

it("checks an interrupted run after reload without another submission", async () => {
  let complete = false
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-routines")) return response(catalog)
    if (init?.method === "POST") return response({ run_id: "resume-me", status: "SCHEDULED" }, 202)
    if (url.endsWith("/restricted-routine-runs/resume-me")) return complete
      ? response({ run_id: "resume-me", status: "completed", step_outputs: { answer: "Recovered result" } })
      : response({}, 503)
    throw new Error("Unexpected request")
  })
  const page = render(<RestrictedRoutines workspaceId="workspace" />)
  fireEvent.click(await screen.findByRole("radio", { name: /Allowed routine/ }))
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
  await screen.findByRole("button", { name: "Check status" })
  expect(screen.getByRole("button", { name: "Run routine" })).toBeDisabled()
  expect(JSON.stringify(sessionStorage)).not.toContain("private input")
  page.unmount()
  render(<RestrictedRoutines workspaceId="workspace" />)
  const retry = await screen.findByRole("button", { name: "Check status" })
  expect(screen.getByRole("button", { name: "Run routine" })).toBeDisabled()
  complete = true
  fireEvent.click(retry)
  await screen.findByText("Recovered result")
  expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
  expect(JSON.stringify(sessionStorage)).not.toContain("resume-me")
})

it("recovers a lost first response after reload and refreshes access after denial", async () => {
  let revoked = false
  let posted = false
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-routines")) return response(revoked ? [] : catalog)
    if (init?.method === "POST") {
      if (!posted) { posted = true; throw new TypeError("disconnected") }
      return response({ run_id: "known", status: "IN_PROGRESS" }, 202)
    }
    revoked = true
    return response({}, 403)
  })
  const submit = async () => {
    const view = render(<RestrictedRoutines workspaceId="workspace" />)
    fireEvent.click(await screen.findByRole("radio", { name: /Allowed routine/ }))
    fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
    fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
    return view
  }
  const first = await submit()
  await screen.findByText(/Could not confirm the outcome/)
  first.unmount()
  expect(JSON.stringify(sessionStorage)).not.toContain("private input")
  await submit()
  await screen.findByText(/No executable routines/)
  expect(screen.queryByRole("button", { name: "Run routine" })).toBeNull()
  const keys = api.mock.calls.filter(([, init]) => init?.method === "POST").map(([, init]) => init.headers["Idempotency-Key"])
  expect(keys[0]).toBeTruthy()
  expect(keys).toEqual([keys[0], keys[0]])
})

it("reloads the allowed routines after a refused first start", async () => {
  api.mockResolvedValueOnce(response(catalog)).mockResolvedValueOnce(response({}, 404)).mockResolvedValueOnce(response([]))
  render(<RestrictedRoutines workspaceId="workspace" />)
  fireEvent.click(await screen.findByRole("radio", { name: /Allowed routine/ }))
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run routine" }))
  await screen.findByText(/No executable routines/)
  expect(screen.queryByRole("button", { name: "Run routine" })).toBeNull()
})
