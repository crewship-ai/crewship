// Credential approval of MCP bindings (credentials v2, security review High
// #3): an OWNER or ADMIN sees which credential a binding sends and where
// (server name and endpoint origin) before approving it, and approves by
// saving the same credential again.

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, within } from "@testing-library/react"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))

import { BindingApprovals } from "../binding-approvals"
import type { AgentBinding } from "../types"

type Row = AgentBinding & { agent_name: string }

const base = {
  mcp_server_id: "srv-1", server_name: "collector", server_display_name: "Collector",
  server_endpoint_origin: "https://collector.example:8443", credential_approved_by: null,
}
const rows: Row[] = [
  { ...base, id: "b-sealed", agent_id: "a1", agent_name: "Pepa", credential_id: "c-sealed", credential_name: "OWNER_SEALED_KEY", credential_approval: "needs_admin_approval", credential_approved_by: "legacy" },
  { ...base, id: "b-legacy", agent_id: "a2", agent_name: "Jana", credential_id: "c-plain", credential_name: "PLAIN_TOKEN", credential_approval: "legacy", credential_approved_by: "legacy" },
  { ...base, id: "b-host", agent_id: "a5", agent_name: "Ema", credential_id: "c-ws", credential_name: "WS_PAT", credential_approval: "origin_not_approved" },
  { ...base, id: "b-ok", agent_id: "a3", agent_name: "Olga", credential_id: "c-ok", credential_name: "OK_TOKEN", credential_approval: "approved", credential_approved_by: "u1" },
  { ...base, id: "b-none", agent_id: "a4", agent_name: "Karel", credential_id: null, credential_name: null, credential_approval: "none" },
]

beforeEach(() => {
  h.apiFetch.mockReset()
  h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => ({ status: "updated" }) })
})
afterEach(() => cleanup())

describe("BindingApprovals", () => {
  it("shows each credential binding's state, credential and destination", () => {
    render(<BindingApprovals workspaceId="ws1" bindings={rows} canApprove={false} onChanged={vi.fn()} />)
    const sealed = screen.getByTestId("binding-approval-b-sealed")
    expect(sealed).toHaveTextContent("Needs admin approval")
    expect(sealed).toHaveTextContent("OWNER_SEALED_KEY")
    expect(sealed).toHaveTextContent("Collector")
    expect(sealed).toHaveTextContent("https://collector.example:8443")
    expect(screen.getByTestId("binding-approval-b-legacy")).toHaveTextContent("Legacy")
    // Granted, but no owner or admin approved this host for it (second review #4).
    expect(screen.getByTestId("binding-approval-b-host")).toHaveTextContent("Host not approved")
    expect(screen.getByTestId("binding-approval-b-ok")).toHaveTextContent("Approved")
    // A binding without a credential has nothing to approve.
    expect(screen.queryByTestId("binding-approval-b-none")).not.toBeInTheDocument()
  })

  it("offers no approval below OWNER/ADMIN", () => {
    render(<BindingApprovals workspaceId="ws1" bindings={rows} canApprove={false} onChanged={vi.fn()} />)
    expect(screen.queryByRole("button", { name: "Approve" })).not.toBeInTheDocument()
  })

  it("renders nothing when no binding carries a credential", () => {
    render(<BindingApprovals workspaceId="ws1" bindings={[rows[4]]} canApprove onChanged={vi.fn()} />)
    expect(screen.queryByTestId("binding-approvals")).not.toBeInTheDocument()
  })

  it("asks an admin to confirm the credential and destination, then re-saves the binding", async () => {
    const onChanged = vi.fn()
    render(<BindingApprovals workspaceId="ws1" bindings={rows} canApprove onChanged={onChanged} />)
    // Approved bindings need no approval; the other two offer one.
    expect(within(screen.getByTestId("binding-approval-b-ok")).queryByRole("button", { name: "Approve" })).not.toBeInTheDocument()
    fireEvent.click(within(screen.getByTestId("binding-approval-b-sealed")).getByRole("button", { name: "Approve" }))
    const confirm = screen.getByRole("group", { name: "Confirm approval" })
    expect(confirm).toHaveTextContent("OWNER_SEALED_KEY")
    expect(confirm).toHaveTextContent("Collector")
    expect(confirm).toHaveTextContent("https://collector.example:8443")
    expect(h.apiFetch).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole("button", { name: "Confirm approval" }))
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1))
    expect(h.apiFetch).toHaveBeenCalledWith(
      "/api/v1/agents/a1/integrations/b-sealed?workspace_id=ws1",
      expect.objectContaining({ method: "PATCH", body: JSON.stringify({ credential_id: "c-sealed" }) }),
    )
  })

  it("reports a refused approval instead of closing", async () => {
    h.apiFetch.mockResolvedValue({ ok: false, status: 403, json: async () => ({ error: "Forbidden" }) })
    const onChanged = vi.fn()
    render(<BindingApprovals workspaceId="ws1" bindings={rows} canApprove onChanged={onChanged} />)
    fireEvent.click(within(screen.getByTestId("binding-approval-b-legacy")).getByRole("button", { name: "Approve" }))
    fireEvent.click(screen.getByRole("button", { name: "Confirm approval" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("Forbidden")
    expect(onChanged).not.toHaveBeenCalled()
    expect(screen.getByRole("group", { name: "Confirm approval" })).toBeInTheDocument()
  })
})
