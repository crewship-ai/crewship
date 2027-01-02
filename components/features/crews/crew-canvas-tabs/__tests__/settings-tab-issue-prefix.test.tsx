import { describe, it, expect, vi } from "vitest"
import { render, screen, fireEvent, waitFor, within } from "@testing-library/react"

import { SettingsTab } from "@/components/features/crews/crew-canvas-tabs/settings-tab"
import type { CrewRecord } from "@/components/features/crews/crew-canvas-tabs/types"

// =============================================================================
// #2118 — clearing the issue prefix from the web UI silently no-ops.
//
// `onSave={(v) => patch({ issue_prefix: (v || null) && v.toUpperCase()... })}`
// short-circuits an empty draft to `null`, which the server decodes as "field
// absent" and ignores (`crews_update.go` gates the write on `IssuePrefix !=
// nil`). `""` is the documented clear and is what the CLI sends. The fix
// sends `""` instead of `null`.
//
// The heavy Runtime/Policy/MCP/Escalations sub-panels are stubbed out — they
// fetch their own data on mount and are unrelated to the Profile field under
// test.
// =============================================================================

vi.mock("@/components/features/settings/resource-share-dialog", () => ({
  ResourceShareDialog: ({workspaceId,resource}:{workspaceId:string;resource:{kind:string;id:string}}) => <span data-testid="crew-share" data-workspace-id={workspaceId} data-kind={resource.kind} data-resource-id={resource.id} />,
}))

vi.mock("@/components/features/crews/crew-service-lifecycle", () => ({ CrewServiceLifecycle: () => null }))

const permission = vi.hoisted(() => ({ role: "ADMIN" }))
vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({ role: permission.role }),
}))
vi.mock("@/components/features/crews/crew-service-quotas", () => ({
  CrewServiceQuotas: ({ canManage }: { canManage: boolean }) => <button disabled={!canManage}>Edit service disk policy</button>,
}))

vi.mock("@/components/features/crews/crew-policy-controls", () => ({
  CrewPolicyControls: () => <div data-testid="policy-controls" />,
}))
vi.mock("@/components/features/crews/crew-container-config", () => ({
  CrewContainerConfig: () => <div data-testid="container-config" />,
}))
vi.mock("@/components/features/crews/crew-network-policy", () => ({
  CrewNetworkPolicy: () => <div data-testid="network-policy" />,
}))
vi.mock("@/components/features/crews/crew-mcp-config", () => ({
  CrewMCPConfig: () => <div data-testid="mcp-config" />,
}))
vi.mock("@/components/features/crews/crew-image-freshness", () => ({
  CrewImageFreshness: () => <div data-testid="image-freshness" />,
}))
vi.mock("@/components/features/crews/crew-runtime-config", () => ({
  CrewRuntimeConfig: () => <div data-testid="runtime-config" />,
}))
vi.mock("@/components/features/crews/crew-credential-modes", () => ({
  CrewCredentialModes: ({ crewId, canManage }: { crewId: string; canManage: boolean }) => (
    <div data-testid="credential-modes" data-crew-id={crewId} data-can-manage={String(canManage)} />
  ),
}))
vi.mock("@/components/features/crews/crew-escalations", () => ({
  // Like the real one: the escalations panel brings its own "Escalations" heading.
  CrewEscalations: () => <div data-testid="escalations"><h2>Escalations</h2></div>,
}))

const baseCrew = {
  id: "c1",
  workspace_id: "w1",
  name: "Ops",
  slug: "ops",
  description: "",
  color: null,
  icon: null,
  avatar_style: "bottts-neutral",
  issue_prefix: "ENG",
  network_mode: "free",
  allowed_domains: [],
  container_memory_mb: 2048,
  container_cpus: 1,
  container_ttl_hours: 24,
  runtime_image: null,
  devcontainer_config: null,
  mise_config: null,
  escalation_config: null,
  cached_image: null,
  created_at: new Date("2026-07-27").toISOString(),
  updated_at: new Date("2026-07-27").toISOString(),
} as unknown as CrewRecord

function renderTab(overrides: Partial<CrewRecord> = {}, patch = vi.fn().mockResolvedValue(undefined)) {
  render(
    <SettingsTab
      workspaceId="w1"
      crew={{ ...baseCrew, ...overrides }}
      agentsForCrew={[]}
      patch={patch}
      applyAvatarStyle={vi.fn()}
      onDelete={vi.fn()}
    />,
  )
  // The row's toggle button carries no accessible name until it becomes an
  // <input> (the EditableField only sets aria-label on the editing control),
  // so locate it via the row's visible "Issue prefix" label instead.
  const row = screen.getByText("Issue prefix").closest("div.grid") as HTMLElement
  const field = within(row).getByRole("button")
  return { patch, row, field }
}

describe("Issue prefix field (#2118)", () => {
  it("sends an empty string, not null, when the prefix is cleared", async () => {
    const { patch, field, row } = renderTab({ issue_prefix: "ENG" })
    fireEvent.click(field)
    const input = within(row).getByLabelText("Issue prefix") as HTMLInputElement
    fireEvent.change(input, { target: { value: "" } })
    fireEvent.blur(input)
    await waitFor(() => expect(patch).toHaveBeenCalledWith({ issue_prefix: "" }))
    // Pin the exact bug: the call must NOT have gone out as null.
    expect(patch).not.toHaveBeenCalledWith({ issue_prefix: null })
  })

  it("uppercases and forwards a non-empty prefix, capped at 16 characters", async () => {
    const { patch, field, row } = renderTab({ issue_prefix: "" })
    fireEvent.click(field)
    const input = within(row).getByLabelText("Issue prefix") as HTMLInputElement
    fireEvent.change(input, { target: { value: "engineering-team" } }) // 17 chars
    fireEvent.blur(input)
    await waitFor(() =>
      expect(patch).toHaveBeenCalledWith({ issue_prefix: "ENGINEERING-TEAM".slice(0, 16) }),
    )
  })

  it("advertises the 16-character server limit, not the old 5-character cap", () => {
    renderTab()
    expect(screen.getByText(/max 16/i)).toBeInTheDocument()
    expect(screen.queryByText(/max 5/i)).toBeNull()
  })
})

 it("no longer carries the runtime blocks: disk policy and the container live in Environment", () => {
  render(<SettingsTab workspaceId="w1" crew={baseCrew} agentsForCrew={[]} patch={vi.fn()} applyAvatarStyle={vi.fn()} onDelete={vi.fn()} />)
  expect(screen.queryByRole("button", { name: "Edit service disk policy" })).not.toBeInTheDocument()
  for (const gone of ["Runtime & security", "Container resources", "Network policy"]) expect(screen.queryByText(gone)).not.toBeInTheDocument()
  // One heading: the panel names itself; Settings adds no second "Escalations".
  expect(screen.getAllByRole("heading", { name: "Escalations" })).toHaveLength(1)
})

describe("Credential delivery section (credentials PRD 1.0 M-02)", () => {
  it("shows the crew's credential modes, with exception controls for an admin", () => {
    permission.role = "ADMIN"
    render(<SettingsTab workspaceId="w1" crew={baseCrew} agentsForCrew={[]} patch={vi.fn()} applyAvatarStyle={vi.fn()} onDelete={vi.fn()} />)
    expect(screen.getByRole("heading", { name: "Credential delivery" })).toBeInTheDocument()
    const modes = screen.getByTestId("credential-modes")
    expect(modes).toHaveAttribute("data-crew-id", "c1")
    expect(modes).toHaveAttribute("data-can-manage", "true")
  })

  it("is read-only below ADMIN", () => {
    for (const role of ["MANAGER", "MEMBER", "VIEWER"]) {
      permission.role = role
      const { unmount } = render(<SettingsTab workspaceId="w1" crew={baseCrew} agentsForCrew={[]} patch={vi.fn()} applyAvatarStyle={vi.fn()} />)
      expect(screen.getByTestId("credential-modes")).toHaveAttribute("data-can-manage", "false")
      unmount()
    }
    permission.role = "ADMIN"
  })
})
