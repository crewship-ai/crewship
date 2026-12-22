import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import { RoutineRunArtifacts } from "../routine-run-artifacts"
const api = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api }))

describe("compact run artifacts", () => {
  it("shows a compact empty state only after a successful lookup", async () => {
    api.mockResolvedValue({
      ok: true,
      json: async () => ({ artifacts: [], next_cursor: null }),
    })
    render(<RoutineRunArtifacts workspaceId="ws" runId="run" active={false} compact />)
    expect(await screen.findByText("No saved files.")).toBeInTheDocument()
    expect(screen.queryByText("Saved files and outputs")).not.toBeInTheDocument()
  })
  it("does not turn a failed lookup into a no-files claim", async () => {
    api.mockResolvedValue({ ok: false })
    render(<RoutineRunArtifacts workspaceId="ws" runId="run" active={false} compact />)
    expect(await screen.findByRole("alert")).toHaveTextContent("could not be loaded")
    expect(screen.queryByText(/No saved files|No declared outputs/)).not.toBeInTheDocument()
  })
  const file = {
    id: "a1",
    kind: "file",
    label: "report.txt",
    state: "available",
    source: "",
    error: "",
    execution_path: "/write",
    attempt: 1,
    sha256: "abc",
  }
  const list = { ok: true, json: async () => ({ artifacts: [file], next_cursor: null }) }
  it("says why a file of another crew does not open", async () => {
    api.mockResolvedValueOnce(list).mockResolvedValueOnce({
      ok: false,
      status: 403,
      json: async () => ({ error: "Only members of this crew can open its files.", code: "crew_members_only" }),
    })
    render(<RoutineRunArtifacts workspaceId="ws" runId="run" active={false} />)
    fireEvent.click(await screen.findByRole("button", { name: "Download saved version" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("Only members of this crew can open its files.")
    expect(screen.getByText("report.txt")).toBeInTheDocument()
  })
  it("keeps the plain message for a missing file", async () => {
    api.mockResolvedValueOnce(list).mockResolvedValueOnce({
      ok: false,
      status: 404,
      json: async () => ({ error: "artifact unavailable" }),
    })
    render(<RoutineRunArtifacts workspaceId="ws" runId="run" active={false} />)
    fireEvent.click(await screen.findByRole("button", { name: "Download saved version" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("This file is unavailable.")
  })
})
