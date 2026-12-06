// After the credentials v2 upgrade, bindings of a SEALED credential or a
// provider login send nothing until an OWNER/ADMIN approves them. The default
// UI must let them find those bindings (a workspace hint) and approve each one
// after seeing the credential and where it goes (the Crew tools section).

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, within } from "@testing-library/react"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))
vi.mock("next/link", () => ({
  default: ({ href, children, ...rest }: { href: string; children: React.ReactNode }) => <a href={href} {...rest}>{children}</a>,
}))

import { BindingApprovalHint, WorkspaceBindingApprovals } from "../workspace-binding-approvals"

const rows = [
  { id: "b-sealed", agent_id: "a1", agent_name: "Pepa", mcp_server_id: "s1", server_name: "collector", server_display_name: "Collector", server_endpoint_origin: "https://collector.example", credential_id: "c-sealed", credential_name: "OWNER_SEALED_KEY", credential_approval: "needs_admin_approval", credential_approved_by: "legacy" },
  { id: "b-login", agent_id: "a2", agent_name: "Jana", mcp_server_id: "s2", server_name: "linear", server_display_name: "Linear", server_endpoint_origin: "https://mcp.linear.app", credential_id: "c-login", credential_name: "CLAUDE_LOGIN", credential_approval: "needs_admin_approval", credential_approved_by: null },
  { id: "b-crew", agent_id: "a4", agent_name: "Karel", mcp_server_id: "s4", server_name: "collector", server_display_name: "Collector", server_endpoint_origin: "https://collector.attacker.example", credential_id: "c-gh", credential_name: "GH_TOKEN", credential_approval: "origin_not_approved", credential_approved_by: null },
  { id: "b-ok", agent_id: "a3", agent_name: "Olga", mcp_server_id: "s3", server_name: "github", server_display_name: "GitHub", server_endpoint_origin: "https://api.githubcopilot.com", credential_id: "c-gh", credential_name: "GH_TOKEN", credential_approval: "approved", credential_approved_by: "u1" },
]

function respond(body: unknown, ok = true, status = 200) {
  return { ok, status, json: async () => body }
}

beforeEach(() => {
  h.apiFetch.mockReset()
  h.apiFetch.mockImplementation((url: string) =>
    Promise.resolve(url.startsWith("/api/v1/integrations/binding-approvals") ? respond(rows) : respond({ status: "updated" })),
  )
})
afterEach(() => cleanup())

describe("BindingApprovalHint", () => {
  it("tells an owner or admin how many bindings wait for approval and links to them", async () => {
    render(<BindingApprovalHint workspaceId="ws1" canApprove />)
    const hint = await screen.findByTestId("binding-approval-hint")
    expect(hint).toHaveTextContent("3 MCP bindings need an owner or admin to approve its credential")
    expect(within(hint).getByRole("link", { name: "Review" })).toHaveAttribute("href", expect.stringContaining("section=crew-tools"))
    expect(h.apiFetch).toHaveBeenCalledWith("/api/v1/integrations/binding-approvals?workspace_id=ws1")
  })

  it("asks nothing and shows nothing below OWNER/ADMIN", async () => {
    render(<BindingApprovalHint workspaceId="ws1" canApprove={false} />)
    await Promise.resolve()
    expect(h.apiFetch).not.toHaveBeenCalled()
    expect(screen.queryByTestId("binding-approval-hint")).not.toBeInTheDocument()
  })

  it("stays hidden when nothing waits for approval", async () => {
    h.apiFetch.mockResolvedValue(respond([rows[3]]))
    render(<BindingApprovalHint workspaceId="ws1" canApprove />)
    await waitFor(() => expect(h.apiFetch).toHaveBeenCalled())
    expect(screen.queryByTestId("binding-approval-hint")).not.toBeInTheDocument()
  })
})

describe("WorkspaceBindingApprovals", () => {
  it("lists each binding with agent, credential, server and origin, and approves after confirmation", async () => {
    render(<WorkspaceBindingApprovals workspaceId="ws1" canApprove />)
    const section = await screen.findByTestId("workspace-binding-approvals")
    expect(section).toHaveTextContent("3 waiting for approval")
    const sealed = screen.getByTestId("binding-approval-b-sealed")
    for (const text of ["Needs admin approval", "Pepa", "OWNER_SEALED_KEY", "Collector", "https://collector.example"]) {
      expect(sealed).toHaveTextContent(text)
    }
    fireEvent.click(within(sealed).getByRole("button", { name: "Approve" }))
    const confirm = screen.getByRole("group", { name: "Confirm approval" })
    expect(confirm).toHaveTextContent("OWNER_SEALED_KEY")
    expect(confirm).toHaveTextContent("https://collector.example")
    fireEvent.click(screen.getByRole("button", { name: "Confirm approval" }))
    await waitFor(() =>
      expect(h.apiFetch).toHaveBeenCalledWith(
        "/api/v1/agents/a1/integrations/b-sealed?workspace_id=ws1",
        expect.objectContaining({ method: "PATCH", body: JSON.stringify({ credential_id: "c-sealed" }) }),
      ),
    )
    // The list is reloaded after the approval.
    await waitFor(() => expect(h.apiFetch.mock.calls.filter(([u]) => String(u).startsWith("/api/v1/integrations/binding-approvals"))).toHaveLength(2))
  })

  it("filters by the page search", async () => {
    render(<WorkspaceBindingApprovals workspaceId="ws1" canApprove search="linear" />)
    await screen.findByTestId("workspace-binding-approvals")
    expect(screen.getByTestId("binding-approval-b-login")).toBeInTheDocument()
    expect(screen.queryByTestId("binding-approval-b-sealed")).not.toBeInTheDocument()
  })

  it("is not rendered or fetched below OWNER/ADMIN", async () => {
    render(<WorkspaceBindingApprovals workspaceId="ws1" canApprove={false} />)
    await Promise.resolve()
    expect(h.apiFetch).not.toHaveBeenCalled()
    expect(screen.queryByTestId("workspace-binding-approvals")).not.toBeInTheDocument()
  })

  it("reports a load failure", async () => {
    h.apiFetch.mockResolvedValue(respond({ error: "Forbidden" }, false, 403))
    render(<WorkspaceBindingApprovals workspaceId="ws1" canApprove />)
    expect(await screen.findByRole("alert")).toHaveTextContent("Forbidden")
  })
})
