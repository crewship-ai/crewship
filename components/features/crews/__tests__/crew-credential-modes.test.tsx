// The crew's credential modes (credentials PRD 1.0 M-02): what each credential
// of the crew would be at the next run, refused items called out first, and
// exception controls only for an admin.

import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"
import { CrewCredentialModes } from "../crew-credential-modes"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))

const payload = {
  crew_id: "crew_1",
  mcp_gateway_v1: false,
  summary: { PROTECTED: 1, EXCEPTION: 1, REFUSED: 2 },
  credentials: [
    { credential_id: "c-sealed", name: "SEALED_SECRET", type: "SECRET", provider: "NONE", sensitivity: "SEALED", delivery_mode: "REFUSED", delivery_reason: "sealed_agent_plaintext", delivery_consumers: ["agent_env"], agent_delivery_exception: null },
    { credential_id: "c-mcp", name: "MCP_BEARER", type: "API_KEY", provider: "NONE", sensitivity: "STANDARD", delivery_mode: "REFUSED", delivery_reason: "no_protected_path", delivery_consumers: ["agent_file"], agent_delivery_exception: null },
    { credential_id: "c-gh", name: "GH_TOKEN", type: "SECRET", provider: "GITHUB", sensitivity: "STANDARD", delivery_mode: "EXCEPTION", delivery_reason: "admin_exception", delivery_consumers: ["agent_env"], agent_delivery_exception: { reason: "gh CLI", approved_by: "u1", approved_at: "2026-12-05T10:00:00Z" } },
    { credential_id: "c-llm", name: "ANTHROPIC_KEY", type: "API_KEY", provider: "ANTHROPIC", sensitivity: "STANDARD", delivery_mode: "PROTECTED", delivery_reason: "sidecar", delivery_consumers: ["sidecar_proxy"], agent_delivery_exception: null },
  ],
}

beforeEach(() => {
  h.apiFetch.mockReset()
  h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => payload })
})

describe("CrewCredentialModes", () => {
  it("loads the crew view and shows every credential with its mode", async () => {
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage={false} />)
    await screen.findByTestId("crew-credential-modes")
    expect(h.apiFetch).toHaveBeenCalledWith("/api/v1/crews/crew_1/credential-modes?workspace_id=ws1")
    for (const name of ["SEALED_SECRET", "MCP_BEARER", "GH_TOKEN", "ANTHROPIC_KEY"]) {
      expect(screen.getByRole("link", { name })).toBeInTheDocument()
    }
    expect(screen.getAllByText("Refused")).toHaveLength(2)
    expect(screen.getByText("Exception")).toBeInTheDocument()
    expect(screen.getByText("Protected")).toBeInTheDocument()
    expect(screen.getByLabelText("Credential mode summary")).toHaveTextContent("1 protected · 1 exception · 2 refused")
  })

  it("calls out refused items prominently, by name", async () => {
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage={false} />)
    const alert = await screen.findByRole("alert")
    expect(alert).toHaveTextContent("2 credentials are refused")
    expect(alert).toHaveTextContent("SEALED_SECRET, MCP_BEARER")
  })

  it("shows no refused banner when nothing is refused", async () => {
    h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => ({ ...payload, summary: { PROTECTED: 1 }, credentials: [payload.credentials[3]] }) })
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage={false} />)
    await screen.findByTestId("crew-credential-modes")
    expect(screen.queryByRole("alert")).not.toBeInTheDocument()
  })

  it("reports an unexpected response instead of crashing the Settings tab", async () => {
    // An old server or a mock that answers with an array must not take the
    // whole crew Settings tab down with a TypeError.
    for (const body of [[], {}, { credentials: "x", summary: {} }, { credentials: [], summary: null }]) {
      h.apiFetch.mockResolvedValueOnce({ ok: true, status: 200, json: async () => body })
      const { unmount } = render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage={false} />)
      expect(await screen.findByRole("alert")).toHaveTextContent("Unexpected response")
      unmount()
    }
  })

  it("offers no Manage control below ADMIN", async () => {
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage={false} />)
    await screen.findByTestId("crew-credential-modes")
    expect(screen.queryByRole("button", { name: /manage/i })).not.toBeInTheDocument()
  })

  it("lets an admin open the exception controls of a refused item", async () => {
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage />)
    await screen.findByTestId("crew-credential-modes")
    const manage = screen.getAllByRole("button", { name: "Manage" })
    expect(manage).toHaveLength(4)
    fireEvent.click(manage[1]) // MCP_BEARER: refused, approvable
    expect(screen.getByRole("button", { name: /allow exception/i })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Close" }))
    fireEvent.click(screen.getAllByRole("button", { name: "Manage" })[0]) // sealed: never approvable
    expect(screen.queryByRole("button", { name: /allow exception/i })).not.toBeInTheDocument()
  })

  // OpenCode puts the key of every provider its model is not routed to into
  // the agent env: that key needs an exception (REFUSED without one), while
  // the routed provider's key stays in the sidecar (PROTECTED). The view must
  // keep the two apart, down to where each is delivered.
  it("tells an OpenCode env-delivered key apart from a sidecar-only key", async () => {
    const opencode = {
      ...payload,
      summary: { PROTECTED: 1, REFUSED: 1 },
      credentials: [
        { credential_id: "c-env", name: "ANTHROPIC_KEY", type: "API_KEY", provider: "ANTHROPIC", sensitivity: "STANDARD", delivery_mode: "REFUSED", delivery_reason: "no_protected_path", delivery_consumers: ["agent_env"], agent_delivery_exception: null },
        { credential_id: "c-routed", name: "OPENROUTER_KEY", type: "API_KEY", provider: "OPENROUTER", sensitivity: "STANDARD", delivery_mode: "PROTECTED", delivery_reason: "sidecar", delivery_consumers: ["sidecar_proxy"], agent_delivery_exception: null },
      ],
    }
    h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => opencode })
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage />)
    await screen.findByTestId("crew-credential-modes")
    const [envRow, routedRow] = screen.getAllByRole("listitem")
    expect(envRow).toHaveTextContent("Refused")
    expect(envRow).toHaveTextContent("No protected path exists for this use, and no exception is approved.")
    expect(routedRow).toHaveTextContent("Protected")
    expect(routedRow).toHaveTextContent("Delivered through the sidecar.")
    fireEvent.click(screen.getAllByRole("button", { name: "Manage" })[0])
    expect(screen.getByText("Delivered to: agent environment")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: /allow exception/i })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Close" }))
    fireEvent.click(screen.getAllByRole("button", { name: "Manage" })[1])
    expect(screen.getByText("Delivered to: LLM proxy")).toBeInTheDocument()
  })

  it("reports a load failure instead of an empty list", async () => {
    h.apiFetch.mockResolvedValue({ ok: false, status: 404, json: async () => ({ error: "Crew not found" }) })
    render(<CrewCredentialModes workspaceId="ws1" crewId="crew_1" canManage />)
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Crew not found"))
    expect(screen.queryByText(/no credentials reach/i)).not.toBeInTheDocument()
  })
})
